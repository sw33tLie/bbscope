package hackerone

import (
	"context"
	"encoding/base64"
	"fmt"
	"math/big"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/sw33tLie/bbscope/v2/internal/utils"
	"github.com/sw33tLie/bbscope/v2/pkg/platforms"
	"github.com/sw33tLie/bbscope/v2/pkg/scope"
	"github.com/sw33tLie/bbscope/v2/pkg/whttp"
	"github.com/tidwall/gjson"
)

// Poller adapts existing H1 code to the generic PlatformPoller interface.
type Poller struct {
	authB64         string
	bbpSet          map[string]bool
	sendHTTPRequest func(*whttp.WHTTPReq) (*whttp.WHTTPRes, error)
}

// NewPoller builds a HackerOne poller from username and API token.
func NewPoller(username, token string) *Poller {
	raw := username + ":" + token
	return &Poller{
		authB64: base64.StdEncoding.EncodeToString([]byte(raw)),
		bbpSet:  map[string]bool{},
		sendHTTPRequest: func(req *whttp.WHTTPReq) (*whttp.WHTTPRes, error) {
			return whttp.SendHTTPRequest(req, nil)
		},
	}
}

func (p *Poller) Name() string { return "h1" }

func (p *Poller) Authenticate(ctx context.Context, cfg platforms.AuthConfig) error {
	if cfg.Username != "" && cfg.Token != "" {
		raw := cfg.Username + ":" + cfg.Token
		p.authB64 = base64.StdEncoding.EncodeToString([]byte(raw))
	}
	return nil
}

func (p *Poller) ListProgramHandles(ctx context.Context, opts platforms.PollOptions) ([]string, error) {
	p.bbpSet = map[string]bool{}
	var handles []string
	currentURL := "https://api.hackerone.com/v1/hackers/programs?page%5Bsize%5D=100"
	for {
		res, err := p.sendHTTPRequest(&whttp.WHTTPReq{
			Method:  "GET",
			URL:     currentURL,
			Headers: []whttp.WHTTPHeader{{Name: "Authorization", Value: "Basic " + p.authB64}},
		})

		if err != nil {
			utils.Log.Warn("HTTP request failed, retrying: ", err)
			time.Sleep(2 * time.Second)
			continue
		}

		if res.StatusCode == 400 && strings.Contains(res.BodyString, "\"Invalid Parameter\"") {
			break // API pagination limit reached, return what we have
		}
		if res.StatusCode != 200 {
			return nil, fmt.Errorf("fetching failed. Got status Code: %d", res.StatusCode)
		}

		for i := 0; i < int(gjson.Get(res.BodyString, "data.#").Int()); i++ {
			handle := gjson.Get(res.BodyString, "data."+strconv.Itoa(i)+".attributes.handle").Str
			state := gjson.Get(res.BodyString, "data."+strconv.Itoa(i)+".attributes.state").Str
			submissionState := gjson.Get(res.BodyString, "data."+strconv.Itoa(i)+".attributes.submission_state").Str
			offersBounties := gjson.Get(res.BodyString, "data."+strconv.Itoa(i)+".attributes.offers_bounties").Bool()

			if !includeProgram(state, submissionState, offersBounties, opts) {
				continue
			}

			handles = append(handles, handle)
			p.bbpSet[handle] = offersBounties
		}

		currentURL = gjson.Get(res.BodyString, "links.next").Str
		if currentURL == "" {
			break
		}
	}
	return handles, nil
}

func includeProgram(state, submissionState string, offersBounties bool, opts platforms.PollOptions) bool {
	if submissionState != "open" {
		return false
	}
	isPrivate := state == "soft_launched"
	isPublic := state == "public_mode"
	if opts.PrivateOnly && !isPrivate {
		return false
	}
	if opts.PublicOnly && !isPublic {
		return false
	}
	return !opts.BountyOnly || offersBounties
}

func (p *Poller) FetchProgramScope(ctx context.Context, handle string, opts platforms.PollOptions) (scope.ProgramData, error) {
	pData := p.programData(handle)
	cursor := "0"
	categoryStrings := scope.GetAllStringsForCategories(opts.Categories)

	for {
		currentPageURL := structuredScopesURL(handle, cursor)
		var res *whttp.WHTTPRes
		var err error
		retries := 3
		var statusCode int

		for retries > 0 {
			res, err = p.sendHTTPRequest(&whttp.WHTTPReq{
				Method:  "GET",
				URL:     currentPageURL,
				Headers: []whttp.WHTTPHeader{{Name: "Authorization", Value: "Basic " + p.authB64}},
			})

			if err == nil && strings.Contains(res.BodyString, "\"data\":") {
				statusCode = res.StatusCode
				break
			}
			// Don't retry on non-retryable HTTP errors
			if err == nil && res != nil && (res.StatusCode == 400 || res.StatusCode == 403 || res.StatusCode == 404) {
				statusCode = res.StatusCode
				break
			}
			retries--
			if retries > 0 {
				select {
				case <-ctx.Done():
					return pData, ctx.Err()
				case <-time.After(2 * time.Second):
				}
			}
		}

		if retries == 0 || (res != nil && !strings.Contains(res.BodyString, "\"data\":")) {
			return pData, fmt.Errorf(
				"failed to retrieve complete scope for %s after 3 attempts (status %d, collected %d entries)",
				handle,
				statusCode,
				len(pData.InScope)+len(pData.OutOfScope),
			)
		}
		if res.StatusCode != 200 {
			return pData, fmt.Errorf(
				"failed to retrieve complete scope for %s: status %d after collecting %d entries",
				handle,
				res.StatusCode,
				len(pData.InScope)+len(pData.OutOfScope),
			)
		}

		assetCount := int(gjson.Get(res.BodyString, "data.#").Int())
		if assetCount == 0 {
			break
		}

		nextCursor, err := nextScopeCursor(res.BodyString, cursor)
		if err != nil {
			return pData, fmt.Errorf("invalid scope page for %s: %w", handle, err)
		}
		isDumpAll := categoryStrings == nil

		for i := range assetCount {
			assetCategory := strings.ToLower(gjson.Get(res.BodyString, "data."+strconv.Itoa(i)+".attributes.asset_type").Str)
			catFound := isDumpAll
			if !isDumpAll {
				if slices.Contains(categoryStrings, assetCategory) {
					catFound = true
				}
			}

			if catFound {
				eligibleForBounty := gjson.Get(res.BodyString, "data."+strconv.Itoa(i)+".attributes.eligible_for_bounty").Bool()
				eligibleForSubmission := gjson.Get(res.BodyString, "data."+strconv.Itoa(i)+".attributes.eligible_for_submission").Bool()
				instruction := strings.ReplaceAll(gjson.Get(res.BodyString, "data."+strconv.Itoa(i)+".attributes.instruction").Str, "\n", "  ")
				target := gjson.Get(res.BodyString, "data."+strconv.Itoa(i)+".attributes.asset_identifier").Str

				if eligibleForSubmission {
					if !opts.BountyOnly || eligibleForBounty {
						pData.InScope = append(pData.InScope, scope.ScopeElement{
							Target:      target,
							Description: instruction,
							Category:    assetCategory,
							IsBBP:       eligibleForBounty,
						})
					}
				} else {
					pData.OutOfScope = append(pData.OutOfScope, scope.ScopeElement{
						Target:      target,
						Description: instruction,
						Category:    assetCategory,
						IsBBP:       eligibleForBounty,
					})
				}
			}
		}

		if opts.BountyOnly && len(pData.InScope) == 0 {
			pData.OutOfScope = []scope.ScopeElement{}
		}

		cursor = nextCursor
	}
	return pData, nil
}

func structuredScopesURL(handle, cursor string) string {
	query := url.Values{}
	query.Set("filter[id__gt]", cursor)
	query.Set("page[size]", "100")
	return "https://api.hackerone.com/v1/hackers/programs/" + url.PathEscape(handle) + "/structured_scopes?" + query.Encode()
}

func nextScopeCursor(body, previousCursor string) (string, error) {
	previous, ok := new(big.Int).SetString(previousCursor, 10)
	if !ok {
		return "", fmt.Errorf("cursor %q is not an integer", previousCursor)
	}

	items := gjson.Get(body, "data").Array()
	if len(items) == 0 {
		return "", fmt.Errorf("scope page has no entries")
	}

	last := new(big.Int).Set(previous)
	for i, item := range items {
		idText := item.Get("id").String()
		id, valid := new(big.Int).SetString(idText, 10)
		if !valid {
			return "", fmt.Errorf("scope entry %d has invalid ID %q", i, idText)
		}
		if id.Cmp(last) <= 0 {
			return "", fmt.Errorf("scope cursor did not advance: ID %s followed %s", id, last)
		}
		last = id
	}

	return last.String(), nil
}

func (p *Poller) programData(handle string) scope.ProgramData {
	pData := scope.ProgramData{Url: "https://hackerone.com/" + handle}
	if offersBounties, ok := p.bbpSet[handle]; ok {
		pData.OffersBounties = &offersBounties
	}
	return pData
}
