package bugcrowd

import (
	"context"
	"crypto/tls"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/PuerkitoBio/goquery"
	"github.com/hashicorp/go-retryablehttp"
	"github.com/sw33tLie/bbscope/v2/internal/utils"
	"github.com/sw33tLie/bbscope/v2/pkg/otp"
	"github.com/sw33tLie/bbscope/v2/pkg/scope"
	"github.com/sw33tLie/bbscope/v2/pkg/whttp"
	"github.com/tidwall/gjson"
)

const (
	USER_AGENT               = "Mozilla/5.0 (X11; Linux x86_64; rv:82.0) Gecko/20100101 Firefox/82.0"
	RATE_LIMIT_SLEEP_SECONDS = 5

	WAF_BANNED_ERROR = "you are temporarily WAF banned, change IP or wait a few hours"
)

// Rate-limiting types and global channel
type rateLimitedResult struct {
	res *whttp.WHTTPRes
	err error
}

type rateLimitedRequest struct {
	req        *whttp.WHTTPReq
	client     *retryablehttp.Client // Can be nil
	resultChan chan rateLimitedResult
}

var rateLimitRequestChan chan rateLimitedRequest

func init() {
	// Initialize the rate-limited request channel and start the worker
	rateLimitRequestChan = make(chan rateLimitedRequest)
	go rateLimitedRequestWorker()
}

func rateLimitedRequestWorker() {
	ticker := time.NewTicker(1 * time.Second) // one request per second (otherwise bugcrowd WAF bans us)
	defer ticker.Stop()
	for r := range rateLimitRequestChan {
		<-ticker.C // Wait for ticker; limits to one request per second
		res, err := whttp.SendHTTPRequest(r.req, r.client)
		r.resultChan <- rateLimitedResult{res: res, err: err}
	}
}

// rateLimitedSendHTTPRequest is a wrapper for whttp.SendHTTPRequest that enforces the 1-req/sec rate limit.
func rateLimitedSendHTTPRequest(req *whttp.WHTTPReq, client *retryablehttp.Client) (*whttp.WHTTPRes, error) {
	resultChan := make(chan rateLimitedResult, 1)
	rateLimitRequestChan <- rateLimitedRequest{
		req:        req,
		client:     client,
		resultChan: resultChan,
	}
	result := <-resultChan
	return result.res, result.err
}

// Automated email + password login with Okta MFA flow.
func Login(email, password, otpSecret, proxy string) (string, error) {
	jar, err := cookiejar.New(nil)
	if err != nil {
		return "", err
	}

	retryClient := retryablehttp.NewClient()
	retryClient.Logger = log.New(io.Discard, "", 0)
	retryClient.RetryMax = 0 // No retries for login flow — redirects have side effects
	retryClient.CheckRetry = func(_ context.Context, _ *http.Response, _ error) (bool, error) {
		return false, nil
	}
	retryClient.HTTPClient.Jar = jar

	if proxy != "" {
		proxyURL, err := url.Parse(proxy)
		if err != nil {
			return "", fmt.Errorf("invalid proxy URL: %v", err)
		}

		retryClient.HTTPClient.Transport = &http.Transport{
			Proxy: http.ProxyURL(proxyURL),
			TLSClientConfig: &tls.Config{
				InsecureSkipVerify: true,
				CipherSuites: []uint16{
					tls.TLS_ECDHE_RSA_WITH_AES_128_CBC_SHA,
					tls.TLS_ECDHE_RSA_WITH_AES_256_CBC_SHA,
				},
				PreferServerCipherSuites: true,
				MinVersion:               tls.VersionTLS11,
				MaxVersion:               tls.VersionTLS11,
			},
		}
		whttp.SetupProxy(proxy)
	}

	firstRes, err := rateLimitedSendHTTPRequest(
		&whttp.WHTTPReq{
			Method: "GET",
			URL:    "https://identity.bugcrowd.com/login?user_hint=researcher&returnTo=https%3A%2F%2Fbugcrowd.com%2Fdashboard",
			Headers: []whttp.WHTTPHeader{
				{Name: "User-Agent", Value: USER_AGENT},
			},
		}, retryClient)
	if err != nil {
		return "", err
	}
	if firstRes.StatusCode == 403 || firstRes.StatusCode == 406 {
		return "", errors.New(WAF_BANNED_ERROR)
	}

	// Trigger the OAuth2 redirect chain from identity.bugcrowd.com to Okta.
	// This hits /login/hacker/oauth2/authorization/hacker which 302-redirects to
	// login.hackers.bugcrowd.com/oauth2/default/v1/authorize, where Okta renders
	// the sign-in widget page containing the stateToken we need for the IDX flow.
	// Note: the old POST /login endpoint on identity.bugcrowd.com no longer accepts
	// credentials — it returns 405 Method Not Allowed. All auth now goes through Okta IDX.
	signInURL := "https://identity.bugcrowd.com/login/hacker/oauth2/authorization/hacker?returnTo=https://bugcrowd.com/dashboard"
	signInRes, err := rateLimitedSendHTTPRequest(
		&whttp.WHTTPReq{
			Method: "GET",
			URL:    signInURL,
			Headers: []whttp.WHTTPHeader{
				{Name: "User-Agent", Value: USER_AGENT},
				{Name: "Referer", Value: "https://identity.bugcrowd.com/login?user_hint=researcher&returnTo=https%3A%2F%2Fbugcrowd.com%2Fdashboard"},
			},
		}, retryClient)
	if err != nil {
		return "", err
	}
	if signInRes.StatusCode == 403 || signInRes.StatusCode == 406 {
		return "", errors.New(WAF_BANNED_ERROR)
	}

	// After following redirects, we should be on the Okta sign-in page
	oktaAuthorizeRes := signInRes
	authorizeURL := signInURL // Used as Referer for subsequent Okta API calls

	// Try to find the actual authorize URL from the final response URL or page content
	re := regexp.MustCompile(`https://login\.hackers\.bugcrowd\.com/oauth2/[^"'\s]+`)
	if matches := re.FindString(signInRes.BodyString); matches != "" {
		authorizeURL = matches
	}

	oktaStateTokenFromPage := extractOktaStateToken(oktaAuthorizeRes.BodyString)

	if oktaAuthorizeRes.StatusCode >= 400 {
		if strings.Contains(oktaAuthorizeRes.Headers.Get("Content-Type"), "application/json") {
			errorMsg := gjson.Get(oktaAuthorizeRes.BodyString, "error").String()
			errorDescription := gjson.Get(oktaAuthorizeRes.BodyString, "error_description").String()
			if errorMsg != "" || errorDescription != "" {
				return "", fmt.Errorf("okta error: %s - %s", errorMsg, errorDescription)
			}
		}
		errorPreview := oktaAuthorizeRes.BodyString
		if len(errorPreview) > 500 {
			errorPreview = errorPreview[:500]
		}
		return "", fmt.Errorf("okta authorize endpoint returned error %d: %s", oktaAuthorizeRes.StatusCode, errorPreview)
	}
	if strings.Contains(oktaAuthorizeRes.BodyString, "unexpected internal error") ||
		strings.Contains(oktaAuthorizeRes.BodyString, "Something went wrong") {
		errorPreview := oktaAuthorizeRes.BodyString
		if len(errorPreview) > 500 {
			errorPreview = errorPreview[:500]
		}
		return "", fmt.Errorf("okta returned an error: %s", errorPreview)
	}

	stateToken := ""
	stateHandle := ""

	introspectReqBody := map[string]any{}
	if oktaStateTokenFromPage != "" {
		introspectReqBody["stateToken"] = oktaStateTokenFromPage
	}
	introspectBodyJSON, _ := json.Marshal(introspectReqBody)

	introspectRes, err := rateLimitedSendHTTPRequest(
		&whttp.WHTTPReq{
			Method: "POST",
			URL:    "https://login.hackers.bugcrowd.com/idp/idx/introspect",
			Headers: []whttp.WHTTPHeader{
				{Name: "User-Agent", Value: USER_AGENT},
				{Name: "Content-Type", Value: "application/json"},
				{Name: "Accept", Value: "application/json"},
				{Name: "X-Requested-With", Value: "XMLHttpRequest"},
				{Name: "Origin", Value: "https://login.hackers.bugcrowd.com"},
				{Name: "Referer", Value: authorizeURL},
			},
			Body: string(introspectBodyJSON),
		}, retryClient)
	if err != nil {
		return "", err
	}
	if introspectRes.StatusCode == 403 || introspectRes.StatusCode == 406 {
		return "", errors.New(WAF_BANNED_ERROR)
	}

	updateOktaState(&stateToken, &stateHandle, introspectRes.BodyString)
	if stateHandle == "" && stateToken == "" {
		return "", errors.New("state token/handle not found in Okta introspect response")
	}

	requiresPasswordChallenge := authenticatorRequiresPassword(introspectRes.BodyString)

	if remediationExists(introspectRes.BodyString, "identify") {
		identifyBody := map[string]any{
			"identifier": email,
		}
		addStateFields(identifyBody, stateHandle, stateToken)
		identifyBodyJSON, _ := json.Marshal(identifyBody)

		identifyRes, err := rateLimitedSendHTTPRequest(
			&whttp.WHTTPReq{
				Method: "POST",
				URL:    "https://login.hackers.bugcrowd.com/idp/idx/identify",
				Headers: []whttp.WHTTPHeader{
					{Name: "User-Agent", Value: USER_AGENT},
					{Name: "Content-Type", Value: "application/json"},
					{Name: "Accept", Value: "application/json"},
					{Name: "X-Requested-With", Value: "XMLHttpRequest"},
					{Name: "Origin", Value: "https://login.hackers.bugcrowd.com"},
					{Name: "Referer", Value: authorizeURL},
				},
				Body: string(identifyBodyJSON),
			}, retryClient)
		if err != nil {
			return "", err
		}
		if identifyRes.StatusCode == 403 || identifyRes.StatusCode == 406 {
			return "", errors.New(WAF_BANNED_ERROR)
		}
		updateOktaState(&stateToken, &stateHandle, identifyRes.BodyString)
		if stateHandle == "" && stateToken == "" {
			return "", errors.New("state token/handle not found in Okta identify response")
		}
		requiresPasswordChallenge = authenticatorRequiresPassword(identifyRes.BodyString)
	}

	if requiresPasswordChallenge {
		passwordChallengeBody := map[string]any{
			"credentials": map[string]any{
				"passcode": password,
			},
		}
		addStateFields(passwordChallengeBody, stateHandle, stateToken)
		passwordChallengeBodyJSON, _ := json.Marshal(passwordChallengeBody)

		passwordChallengeRes, err := rateLimitedSendHTTPRequest(
			&whttp.WHTTPReq{
				Method: "POST",
				URL:    "https://login.hackers.bugcrowd.com/idp/idx/challenge/answer",
				Headers: []whttp.WHTTPHeader{
					{Name: "User-Agent", Value: USER_AGENT},
					{Name: "Content-Type", Value: "application/json"},
					{Name: "Accept", Value: "application/json"},
					{Name: "X-Requested-With", Value: "XMLHttpRequest"},
					{Name: "Origin", Value: "https://login.hackers.bugcrowd.com"},
					{Name: "Referer", Value: authorizeURL},
				},
				Body: string(passwordChallengeBodyJSON),
			}, retryClient)
		if err != nil {
			return "", err
		}
		if passwordChallengeRes.StatusCode == 403 || passwordChallengeRes.StatusCode == 406 {
			return "", errors.New(WAF_BANNED_ERROR)
		}
		if gjson.Get(passwordChallengeRes.BodyString, "errorSummary").String() != "" {
			errorSummary := gjson.Get(passwordChallengeRes.BodyString, "errorSummary").String()
			return "", fmt.Errorf("password verification failed: %s", errorSummary)
		}
		updateOktaState(&stateToken, &stateHandle, passwordChallengeRes.BodyString)
		if stateHandle == "" && stateToken == "" {
			return "", errors.New("state token/handle not found in Okta password challenge response")
		}

		if remediationExists(passwordChallengeRes.BodyString, "select-authenticator-authenticate") {
			selectRes, err := selectOktaOTPAuthenticator(passwordChallengeRes.BodyString, stateHandle, stateToken, authorizeURL, retryClient)
			if err != nil {
				return "", err
			}
			if selectRes.StatusCode == 403 || selectRes.StatusCode == 406 {
				return "", errors.New(WAF_BANNED_ERROR)
			}
			if selectRes.StatusCode >= 400 {
				return "", fmt.Errorf("OTP authenticator selection failed: %s", oktaErrorMessage(selectRes.BodyString, selectRes.StatusCode))
			}
			updateOktaState(&stateToken, &stateHandle, selectRes.BodyString)
			if stateHandle == "" && stateToken == "" {
				return "", errors.New("state token/handle not found in Okta OTP selection response")
			}
		}
	}

	otpCode, err := otp.GenerateTOTP(otpSecret, time.Now())
	if err != nil {
		return "", fmt.Errorf("failed to generate TOTP: %v", err)
	}
	if otpCode == "" {
		return "", fmt.Errorf("2FA code is empty")
	}

	challengeAnswerBody := map[string]any{
		"credentials": map[string]any{
			"passcode": otpCode,
		},
	}
	addStateFields(challengeAnswerBody, stateHandle, stateToken)
	challengeAnswerBodyJSON, _ := json.Marshal(challengeAnswerBody)

	challengeRes, err := rateLimitedSendHTTPRequest(
		&whttp.WHTTPReq{
			Method: "POST",
			URL:    "https://login.hackers.bugcrowd.com/idp/idx/challenge/answer",
			Headers: []whttp.WHTTPHeader{
				{Name: "User-Agent", Value: USER_AGENT},
				{Name: "Content-Type", Value: "application/json"},
				{Name: "Accept", Value: "application/json"},
				{Name: "X-Requested-With", Value: "XMLHttpRequest"},
				{Name: "Origin", Value: "https://login.hackers.bugcrowd.com"},
				{Name: "Referer", Value: authorizeURL},
			},
			Body: string(challengeAnswerBodyJSON),
		}, retryClient)
	if err != nil {
		return "", err
	}
	if challengeRes.StatusCode == 403 || challengeRes.StatusCode == 406 {
		return "", errors.New(WAF_BANNED_ERROR)
	}
	if challengeRes.StatusCode >= 400 {
		return "", fmt.Errorf("OTP verification failed: %s", oktaErrorMessage(challengeRes.BodyString, challengeRes.StatusCode))
	}
	if gjson.Get(challengeRes.BodyString, "errorSummary").String() != "" {
		errorSummary := gjson.Get(challengeRes.BodyString, "errorSummary").String()
		return "", fmt.Errorf("OTP verification failed: %s", errorSummary)
	}

	// The OTP challenge response contains a success.href with the token redirect URL.
	// This URL has the correct short stateToken (not the full stateHandle).
	tokenRedirectURL := gjson.Get(challengeRes.BodyString, "success.href").String()
	if tokenRedirectURL == "" {
		// Fallback: try to extract stateToken from the response
		updateOktaState(&stateToken, &stateHandle, challengeRes.BodyString)
		newStateToken := gjson.Get(challengeRes.BodyString, "sessionToken").String()
		if newStateToken == "" {
			if stateToken != "" {
				newStateToken = stateToken
			} else if stateHandle != "" {
				// Use only the part before ~c. as the actual stateToken
				if idx := strings.Index(stateHandle, "~"); idx != -1 {
					newStateToken = stateHandle[:idx]
				} else {
					newStateToken = stateHandle
				}
			}
		}
		tokenRedirectURL = fmt.Sprintf("https://login.hackers.bugcrowd.com/login/token/redirect?stateToken=%s", url.QueryEscape(newStateToken))
	}
	tokenRedirectRes, err := rateLimitedSendHTTPRequest(
		&whttp.WHTTPReq{
			Method: "GET",
			URL:    tokenRedirectURL,
			Headers: []whttp.WHTTPHeader{
				{Name: "User-Agent", Value: USER_AGENT},
				{Name: "Referer", Value: authorizeURL},
			},
		}, retryClient)
	if err != nil {
		return "", err
	}
	if tokenRedirectRes.StatusCode == 403 || tokenRedirectRes.StatusCode == 406 {
		return "", errors.New(WAF_BANNED_ERROR)
	}

	if cookieHeader := buildCookieHeaderFromJar(retryClient.HTTPClient.Jar, "https://bugcrowd.com"); cookieHeader != "" {
		utils.Log.Info("Login OK. Fetching programs, please wait...")
		return cookieHeader, nil
	}

	dashboardRes, err := rateLimitedSendHTTPRequest(
		&whttp.WHTTPReq{
			Method: "GET",
			URL:    "https://bugcrowd.com/dashboard",
			Headers: []whttp.WHTTPHeader{
				{Name: "User-Agent", Value: USER_AGENT},
				{Name: "Referer", Value: "https://identity.bugcrowd.com/"},
			},
		}, retryClient)
	if err != nil {
		return "", err
	}
	if dashboardRes.StatusCode == 403 || dashboardRes.StatusCode == 406 {
		return "", errors.New(WAF_BANNED_ERROR)
	}

	if cookieHeader := buildCookieHeaderFromJar(retryClient.HTTPClient.Jar, "https://bugcrowd.com"); cookieHeader != "" {
		utils.Log.Info("Login OK. Fetching programs, please wait...")
		return cookieHeader, nil
	}

	return "", errors.New("unable to obtain session cookie after completing login flow")
}

func selectOktaOTPAuthenticator(body, stateHandle, stateToken, referer string, client *retryablehttp.Client) (*whttp.WHTTPRes, error) {
	selectURL, authenticatorID := findOTPAuthenticatorSelection(body)
	if selectURL == "" || authenticatorID == "" {
		return nil, errors.New("Okta OTP authenticator option not found")
	}

	selectBody := map[string]any{
		"authenticator": map[string]any{
			"id": authenticatorID,
		},
	}
	addStateFields(selectBody, stateHandle, stateToken)
	selectBodyJSON, _ := json.Marshal(selectBody)

	return rateLimitedSendHTTPRequest(
		&whttp.WHTTPReq{
			Method: "POST",
			URL:    selectURL,
			Headers: []whttp.WHTTPHeader{
				{Name: "User-Agent", Value: USER_AGENT},
				{Name: "Content-Type", Value: "application/json"},
				{Name: "Accept", Value: "application/json"},
				{Name: "X-Requested-With", Value: "XMLHttpRequest"},
				{Name: "Origin", Value: "https://login.hackers.bugcrowd.com"},
				{Name: "Referer", Value: referer},
			},
			Body: string(selectBodyJSON),
		}, client)
}

func findOTPAuthenticatorSelection(body string) (string, string) {
	var href, id string
	gjson.Get(body, "remediation.value").ForEach(func(_, rem gjson.Result) bool {
		if !strings.EqualFold(rem.Get("name").String(), "select-authenticator-authenticate") {
			return true
		}
		href = rem.Get("href").String()
		rem.Get("value").ForEach(func(_, field gjson.Result) bool {
			if field.Get("name").String() != "authenticator" {
				return true
			}
			field.Get("options").ForEach(func(_, option gjson.Result) bool {
				if !optionIsOTP(option) {
					return true
				}
				id = authenticatorOptionID(option)
				return id == ""
			})
			return id == ""
		})
		return id == ""
	})
	if href == "" {
		href = "https://login.hackers.bugcrowd.com/idp/idx/challenge"
	}
	return href, id
}

// optionIsOTP reports whether an Okta select-authenticator option is the TOTP
// authenticator-app factor. Okta labels it "Google Authenticator" (key
// "google_otp"), so matching on the human label for the substring "otp" misses
// it — the reliable signals are the option's methodType form field ("otp") or
// its authenticator key ("google_otp").
func optionIsOTP(option gjson.Result) bool {
	if strings.EqualFold(option.Get("relatesTo.key").String(), "google_otp") {
		return true
	}
	isOTP := false
	option.Get("value.form.value").ForEach(func(_, f gjson.Result) bool {
		if f.Get("name").String() == "methodType" && strings.EqualFold(f.Get("value").String(), "otp") {
			isOTP = true
			return false
		}
		return true
	})
	if isOTP {
		return true
	}
	// Fallback heuristics for label variants across Okta tenants.
	label := strings.ToLower(option.Get("label").String())
	return strings.Contains(label, "otp") || strings.Contains(label, "google authenticator")
}

func authenticatorOptionID(option gjson.Result) string {
	if id := option.Get("value.id").String(); id != "" {
		return id
	}
	if id := option.Get("relatesTo.id").String(); id != "" {
		return id
	}
	var id string
	option.Get("value.form.value").ForEach(func(_, field gjson.Result) bool {
		if field.Get("name").String() == "id" {
			id = field.Get("value").String()
			return false
		}
		return true
	})
	return id
}

func oktaErrorMessage(body string, statusCode int) string {
	for _, path := range []string{
		"errorSummary",
		"messages.value.0.message",
		"error_description",
		"error",
	} {
		if msg := gjson.Get(body, path).String(); msg != "" {
			return msg
		}
	}
	return fmt.Sprintf("Okta returned status %d", statusCode)
}

// StartSessionKeepalive starts a background goroutine that periodically refreshes
// the Bugcrowd session by hitting /auth/session. Returns a stop function.
func StartSessionKeepalive(sessionToken string, interval time.Duration) func() {
	stop := make(chan struct{})
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				res, err := rateLimitedSendHTTPRequest(
					&whttp.WHTTPReq{
						Method: "GET",
						URL:    "https://bugcrowd.com/auth/session?update_activity=false",
						Headers: []whttp.WHTTPHeader{
							{Name: "User-Agent", Value: USER_AGENT},
							{Name: "Cookie", Value: buildSessionCookieHeader(sessionToken)},
							{Name: "Accept", Value: "*/*"},
						},
					}, nil)
				if err != nil {
					utils.Log.Debug("Session keepalive failed: ", err)
				} else {
					remaining := gjson.Get(res.BodyString, "secondsRemaining").Int()
					utils.Log.Debug(fmt.Sprintf("Session keepalive OK, %d seconds remaining", remaining))
				}
			}
		}
	}()
	return func() { close(stop) }
}

func GetProgramHandles(sessionToken string, engagementType string, pvtOnly bool) ([]string, error) {
	pageIndex := 1
	var totalCount int
	paths := []string{}
	fetchedPrograms := make(map[string]bool)
	allHandlersFoundCounter := 0

	listEndpointURL := "https://bugcrowd.com/engagements.json?category=" + engagementType + "&sort_by=promoted&sort_direction=desc&page="

	for {
		var res *whttp.WHTTPRes
		var err error

		headers := []whttp.WHTTPHeader{
			{Name: "User-Agent", Value: USER_AGENT},
		}
		if sessionToken != "" {
			headers = append(headers, whttp.WHTTPHeader{Name: "Cookie", Value: buildSessionCookieHeader(sessionToken)})
		}

		res, err = rateLimitedSendHTTPRequest(
			&whttp.WHTTPReq{
				Method:  "GET",
				URL:     listEndpointURL + strconv.Itoa(pageIndex),
				Headers: headers,
			}, nil)

		if err != nil {
			return nil, err
		}

		if res.StatusCode == 403 || res.StatusCode == 406 {
			return nil, errors.New("you are temporarily WAF banned, change IP or wait a few hours")
		}

		// Assuming res.BodyString is the JSON string response
		result := gjson.Get(string(res.BodyString), "engagements")
		if totalCount == 0 {
			totalCount = int(gjson.Get(string(res.BodyString), "paginationMeta.totalCount").Int())
		}

		// If the engagements array is empty, it means there are no more programs to fetch on subsequent pages.
		if len(result.Array()) == 0 {
			break
		}

		// Iterating over each element in the programs array
		result.ForEach(func(key, value gjson.Result) bool {
			programURL := normalizeBugcrowdHandle(value.Get("briefUrl").String())
			accessStatus := value.Get("accessStatus").String()
			if programURL == "" {
				return true
			}

			// Maintain a counter of unique program URLs found
			if !fetchedPrograms[programURL] {
				allHandlersFoundCounter++
				fetchedPrograms[programURL] = true

				if !pvtOnly || (pvtOnly && accessStatus != "open") {
					paths = append(paths, programURL)
				}
			}

			// Return true to continue iterating
			return true
		})

		// Print the number of programs fetched so far
		// utils.Log.Info("Fetched programs: ", len(paths), " | Total unique programs found: ", allHandlersFoundCounter)

		pageIndex++

		// Check if we have fetched all programs using allHandlersFoundCounter
		if allHandlersFoundCounter >= totalCount {
			break
		}
	}

	return paths, nil
}

func GetProgramScope(handle string, categories string, token string) (pData scope.ProgramData, err error) {
	handle = normalizeBugcrowdHandle(handle)
	isEngagement := strings.HasPrefix(handle, "/engagements/")
	if isEngagement {
		handle = strings.TrimPrefix(handle, "/engagements/")
	}

	if isEngagement {
		pData.Url = "https://bugcrowd.com/engagements/" + strings.TrimPrefix(handle, "/")
	} else {
		pData.Url = "https://bugcrowd.com/" + strings.TrimPrefix(handle, "/")
	}

	if isEngagement {
		getBriefVersionDocument, err := getEngagementBriefVersionDocument("/engagements/"+handle, token)
		if err != nil {
			return pData, err
		}

		if getBriefVersionDocument != "" {
			err = extractScopeFromEngagement(getBriefVersionDocument, categories, token, &pData)
			if err != nil {
				return pData, err
			}
		}
	} else {
		err = extractScopeFromTargetGroups(pData.Url, categories, token, &pData)
		if err != nil {
			return pData, err
		}
	}

	return pData, nil
}

func normalizeBugcrowdHandle(handle string) string {
	handle = strings.TrimSpace(handle)
	if handle == "" {
		return ""
	}

	parsed, err := url.Parse(handle)
	if err == nil && parsed.IsAbs() {
		if !strings.EqualFold(parsed.Host, "bugcrowd.com") {
			return handle
		}
		if parsed.RawQuery != "" {
			return parsed.EscapedPath() + "?" + parsed.RawQuery
		}
		return parsed.EscapedPath()
	}

	if after, ok := strings.CutPrefix(handle, "bugcrowd.com/"); ok {
		return "/" + after
	}
	return handle
}

func getEngagementBriefVersionDocument(handle string, token string) (string, error) {
	headers := []whttp.WHTTPHeader{
		{Name: "User-Agent", Value: USER_AGENT},
		{Name: "Accept", Value: "*/*"},
	}
	if token != "" {
		headers = append(headers, whttp.WHTTPHeader{Name: "Cookie", Value: buildSessionCookieHeader(token)})
	}

	res, err := rateLimitedSendHTTPRequest(
		&whttp.WHTTPReq{
			Method:  "GET",
			URL:     "https://bugcrowd.com" + handle,
			Headers: headers,
		}, nil)

	if err != nil {
		return "", err
	}

	if res.StatusCode == 403 || res.StatusCode == 406 {
		return "", errors.New(WAF_BANNED_ERROR)
	}

	// Likely from a knownHandle we passed that's actually gone now
	if res.StatusCode == 404 {
		return "", nil // it's not an error for which we wanna exit the program
	}

	doc, err := goquery.NewDocumentFromReader(strings.NewReader(res.BodyString))
	if err != nil {
		log.Fatal(err)
		return "", err
	}

	endpoint := engagementBriefEndpoint(doc)
	if endpoint == "" {
		if strings.Contains(res.BodyString, "ResearcherEngagementCompliance") {
			return "", fmt.Errorf("compliance is required to access https://bugcrowd.com%s", handle)
		}
		return "", fmt.Errorf("engagement brief endpoint not found at https://bugcrowd.com%s (status %d)", handle, res.StatusCode)
	}

	return endpoint + ".json", nil
}

func engagementBriefEndpoint(doc *goquery.Document) string {
	const endpointPath = "engagementBriefApi.getBriefVersionDocument"

	if endpointsJSON, exists := doc.Find("div[data-react-class='ResearcherEngagementBrief']").Attr("data-api-endpoints"); exists {
		if endpoint := gjson.Get(endpointsJSON, endpointPath).String(); endpoint != "" {
			return endpoint
		}
	}

	var endpoint string
	doc.Find("[data-api-endpoints]").EachWithBreak(func(_ int, selection *goquery.Selection) bool {
		endpointsJSON, _ := selection.Attr("data-api-endpoints")
		endpoint = gjson.Get(endpointsJSON, endpointPath).String()
		return endpoint == ""
	})
	return endpoint
}

func extractScopeFromEngagement(getBriefVersionDocument, categories, token string, pData *scope.ProgramData) (err error) {
	headers := []whttp.WHTTPHeader{
		{Name: "User-Agent", Value: USER_AGENT},
		{Name: "Accept", Value: "*/*"},
	}
	if token != "" {
		headers = append(headers, whttp.WHTTPHeader{Name: "Cookie", Value: buildSessionCookieHeader(token)})
	}

	res, err := rateLimitedSendHTTPRequest(
		&whttp.WHTTPReq{
			Method:  "GET",
			URL:     "https://bugcrowd.com" + getBriefVersionDocument,
			Headers: headers,
		}, nil)

	if err != nil {
		return err
	}

	if res.StatusCode == 403 || res.StatusCode == 406 {
		return errors.New(WAF_BANNED_ERROR)
	}

	appendScopeFromEngagementJSON(res.BodyString, categories, pData)
	return nil
}

func appendScopeFromEngagementJSON(body, categories string, pData *scope.ProgramData) {
	selectedCategories := scope.GetAllStringsForCategories(categories)
	scopeArray := gjson.Get(body, "data.scope")

	// Iterate over each element of the "scope" array
	scopeArray.ForEach(func(key, value gjson.Result) bool {
		// Check if the scope element is in-scope
		inScope := value.Get("inScope").Bool()

		// Extract the "targets" array for the current scope element
		targetsArray := value.Get("targets")

		// Iterate over each object in the "targets" array
		targetsArray.ForEach(func(objectKey, objectValue gjson.Result) bool {
			// Extract the "name", "uri", "category", and "description" fields for each object
			name := strings.TrimSpace(objectValue.Get("name").String())
			uri := strings.TrimSpace(objectValue.Get("uri").String())
			category := objectValue.Get("category").String()
			description := objectValue.Get("description").String()

			if !bugcrowdCategorySelected(category, selectedCategories) {
				return true
			}
			target := chooseBugcrowdTarget(name, uri)

			if inScope {
				pData.InScope = append(pData.InScope, scope.ScopeElement{Target: target, Description: description, Category: category})
			} else {
				pData.OutOfScope = append(pData.OutOfScope, scope.ScopeElement{Target: target, Description: description, Category: category})
			}

			return true
		})

		return true
	})

}

func extractScopeFromTargetGroups(url string, categories string, token string, pData *scope.ProgramData) error {
	headers := []whttp.WHTTPHeader{
		{Name: "User-Agent", Value: USER_AGENT},
		{Name: "Accept", Value: "*/*"},
	}
	if token != "" {
		headers = append(headers, whttp.WHTTPHeader{Name: "Cookie", Value: buildSessionCookieHeader(token)})
	}

	res, err := rateLimitedSendHTTPRequest(
		&whttp.WHTTPReq{
			Method:  "GET",
			URL:     url + "/target_groups",
			Headers: headers,
		}, nil)

	if err != nil {
		return err
	}

	if res.StatusCode == 403 || res.StatusCode == 406 {
		return errors.New(WAF_BANNED_ERROR)
	}

	// Likely from a knownHandle we passed that's actually gone now
	if res.StatusCode == 404 {
		return nil // it's not an error for which we wanna exit the program
	}

	noScopeTable := true
	for i, scopeTableURL := range gjson.Get(string(res.BodyString), "groups.#.targets_url").Array() {
		inScope := gjson.Get(string(res.BodyString), fmt.Sprintf("groups.%d.in_scope", i)).Bool()
		err = extractScopeFromTargetTable(scopeTableURL.String(), categories, token, pData, inScope)
		if err != nil {
			return err
		}
		noScopeTable = false
	}

	if noScopeTable {
		pData.InScope = append(pData.InScope, scope.ScopeElement{Target: "NO_IN_SCOPE_TABLE", Description: "", Category: ""})
	}

	return nil
}

func extractScopeFromTargetTable(scopeTableURL string, categories string, token string, pData *scope.ProgramData, inScope bool) error {
	headers := []whttp.WHTTPHeader{
		{Name: "User-Agent", Value: USER_AGENT},
		{Name: "Accept", Value: "*/*"},
	}
	if token != "" {
		headers = append(headers, whttp.WHTTPHeader{Name: "Cookie", Value: buildSessionCookieHeader(token)})
	}

	res, err := rateLimitedSendHTTPRequest(
		&whttp.WHTTPReq{
			Method:  "GET",
			URL:     "https://bugcrowd.com" + scopeTableURL,
			Headers: headers,
		}, nil)

	if err != nil {
		return err
	}

	if res.StatusCode == 403 || res.StatusCode == 406 {
		return errors.New(WAF_BANNED_ERROR)
	}

	json := string(res.BodyString)
	targetsCount := gjson.Get(json, "targets.#").Int()

	// Get the list of categories to filter by.
	// If nil, we'll include all categories.
	selectedCategories := scope.GetAllStringsForCategories(categories)

	for i := 0; i < int(targetsCount); i++ {
		targetPath := fmt.Sprintf("targets.%d", i)
		name := strings.TrimSpace(gjson.Get(json, targetPath+".name").String())
		uri := strings.TrimSpace(gjson.Get(json, targetPath+".uri").String())
		category := gjson.Get(json, targetPath+".category").String()
		description := gjson.Get(json, targetPath+".description").String()

		// If selectedCategories is not nil (i.e., not "all"), then we filter.
		if !bugcrowdCategorySelected(category, selectedCategories) {
			continue
		}

		scopeElement := scope.ScopeElement{
			Target:      chooseBugcrowdTarget(name, uri),
			Description: description,
			Category:    category,
		}

		if inScope {
			pData.InScope = append(pData.InScope, scopeElement)
		} else {
			pData.OutOfScope = append(pData.OutOfScope, scopeElement)
		}
	}

	return nil
}

func bugcrowdCategorySelected(category string, selectedCategories []string) bool {
	if selectedCategories == nil {
		return true
	}
	category = strings.ToLower(strings.TrimSpace(category))
	return slices.Contains(selectedCategories, category) || slices.Contains(selectedCategories, scope.NormalizeCategory(category))
}

func chooseBugcrowdTarget(name, uri string) string {
	name = strings.TrimSpace(name)
	uri = strings.TrimSpace(uri)
	if uri == "" || strings.Contains(name, "*") {
		return name
	}
	return uri
}

// buildSessionCookieHeader returns the token as a Cookie header value.
// After Login(), the token is already a full cookie string (all cookies from the jar).
// When passed via --token flag with a raw value, it wraps it as _bugcrowd_session=<value>.
func buildSessionCookieHeader(token string) string {
	if strings.Contains(token, "=") {
		return token
	}
	return "_bugcrowd_session=" + token
}

// buildCookieHeaderFromJar extracts all cookies from the jar for the given URL
// and returns them as a Cookie header string, deduplicating by name.
func buildCookieHeaderFromJar(jar http.CookieJar, rawURL string) string {
	if jar == nil {
		return ""
	}
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	cookies := jar.Cookies(parsed)
	if len(cookies) == 0 {
		return ""
	}
	seen := make(map[string]bool)
	parts := make([]string, 0, len(cookies))
	for _, cookie := range cookies {
		if seen[cookie.Name] {
			continue
		}
		seen[cookie.Name] = true
		parts = append(parts, cookie.Name+"="+cookie.Value)
	}
	return strings.Join(parts, "; ")
}

func decodeOktaEscapes(input string) string {
	if input == "" {
		return ""
	}

	hexRe := regexp.MustCompile(`\\x([0-9a-fA-F]{2})`)
	withUnicode := hexRe.ReplaceAllString(input, `\\u00$1`)
	withUnicode = strings.ReplaceAll(withUnicode, `\\u`, `\u`)

	unquoted, err := strconv.Unquote(`"` + withUnicode + `"`)
	if err != nil {
		return input
	}

	return unquoted
}

func extractOktaStateToken(html string) string {
	if html == "" {
		return ""
	}
	re := regexp.MustCompile(`"stateToken":"([^"]+)"`)
	match := re.FindStringSubmatch(html)
	if len(match) > 1 {
		return decodeOktaEscapes(match[1])
	}
	return ""
}

func updateOktaState(stateToken, stateHandle *string, body string) {
	if stateHandle == nil || stateToken == nil {
		return
	}

	if newHandle := gjson.Get(body, "stateHandle").String(); newHandle != "" {
		*stateHandle = decodeOktaEscapes(newHandle)
	}
	if newToken := gjson.Get(body, "stateToken").String(); newToken != "" {
		*stateToken = decodeOktaEscapes(newToken)
	}
	if *stateToken == "" {
		if token := gjson.Get(body, "token").String(); token != "" {
			*stateToken = decodeOktaEscapes(token)
		}
	}
}

func addStateFields(body map[string]any, stateHandle, stateToken string) {
	if body == nil {
		return
	}
	if stateHandle != "" {
		body["stateHandle"] = stateHandle
	}
	if stateToken != "" {
		body["stateToken"] = stateToken
	}
}

func remediationExists(body, name string) bool {
	found := false
	gjson.Get(body, "remediation.value").ForEach(func(_, value gjson.Result) bool {
		if strings.EqualFold(value.Get("name").String(), name) {
			found = true
			return false
		}
		return true
	})
	return found
}

func authenticatorRequiresPassword(body string) bool {
	authenticatorType := strings.ToLower(gjson.Get(body, "currentAuthenticatorEnrollment.type").String())
	authenticatorKey := strings.ToLower(gjson.Get(body, "currentAuthenticatorEnrollment.key").String())
	if authenticatorType == "password" || authenticatorKey == "password" || authenticatorKey == "okta_password" {
		return true
	}
	// Also check if the challenge-authenticator remediation has a passcode field with label containing "Password"
	found := false
	gjson.Get(body, "remediation.value").ForEach(func(_, rem gjson.Result) bool {
		if strings.EqualFold(rem.Get("name").String(), "challenge-authenticator") {
			rem.Get("value").ForEach(func(_, field gjson.Result) bool {
				if field.Get("name").String() == "credentials" {
					field.Get("form.value").ForEach(func(_, formField gjson.Result) bool {
						label := strings.ToLower(formField.Get("label").String())
						if strings.Contains(label, "password") {
							found = true
							return false
						}
						return true
					})
				}
				return !found
			})
		}
		return !found
	})
	return found
}
