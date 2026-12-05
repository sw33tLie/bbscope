package intigriti

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/sw33tLie/bbscope/v2/pkg/platforms"
	"github.com/sw33tLie/bbscope/v2/pkg/scope"
	"github.com/sw33tLie/bbscope/v2/pkg/whttp"
	"github.com/tidwall/gjson"
)

type Poller struct {
	token       string
	urlToID     map[string]string
	handleToURL map[string]string
}

func NewPoller() *Poller {
	return &Poller{urlToID: map[string]string{}, handleToURL: map[string]string{}}
}

func (p *Poller) Name() string { return "it" }

func (p *Poller) Authenticate(ctx context.Context, cfg platforms.AuthConfig) error {
	if cfg.Token != "" {
		p.token = cfg.Token
	}
	return nil
}

func (p *Poller) ListProgramHandles(ctx context.Context, opts platforms.PollOptions) ([]string, error) {
	p.urlToID = map[string]string{}
	p.handleToURL = map[string]string{}
	offset := 0
	limit := 500
	total := 0
	handles := []string{}

	for {
		res, err := whttp.SendHTTPRequest(&whttp.WHTTPReq{
			Method:  "GET",
			URL:     fmt.Sprintf("https://api.intigriti.com/external/researcher/v1/programs?limit=%d&offset=%d", limit, offset),
			Headers: []whttp.WHTTPHeader{{Name: "Authorization", Value: "Bearer " + p.token}},
		}, nil)

		if err != nil {
			return nil, err
		}

		if res.StatusCode == 401 {
			return nil, fmt.Errorf("invalid auth token")
		}

		body := res.BodyString
		if offset == 0 {
			total = int(gjson.Get(body, "maxCount").Int())
		}

		records := gjson.Get(body, "records").Array()
		for _, record := range records {
			statusID := record.Get("status.id").Int()
			id := record.Get("id").String()
			maxBounty := record.Get("maxBounty.value").Int()
			confidentialityLevel := record.Get("confidentialityLevel.id").Int()
			if !includeProgram(statusID, confidentialityLevel, maxBounty, opts) {
				continue
			}
			programPathParts := strings.Split(record.Get("webLinks.detail").String(), "=")
			if len(programPathParts) < 2 {
				continue
			}
			programPath := programPathParts[1]
			url := "https://app.intigriti.com/researcher" + programPath

			parts := strings.Split(strings.TrimSuffix(url, "/detail"), "/")
			handle := url
			if len(parts) >= 2 {
				handle = parts[len(parts)-2] + "/" + parts[len(parts)-1]
			}

			p.urlToID[handle] = id
			p.handleToURL[handle] = url
			handles = append(handles, handle)
		}

		offset += len(records)
		if offset >= total {
			break
		}
	}
	return handles, nil
}

func includeProgram(statusID, confidentialityLevel, maxBounty int64, opts platforms.PollOptions) bool {
	// 3 = Open, 4 = Suspended. Suspended programs remain included by default
	// for compatibility, but --active-only restricts the result to Open.
	if statusID != 3 && statusID != 4 {
		return false
	}
	if opts.ActiveOnly && statusID != 3 {
		return false
	}
	if opts.PrivateOnly && confidentialityLevel == 4 {
		return false
	}
	return !opts.BountyOnly || maxBounty != 0
}

func (p *Poller) FetchProgramScope(ctx context.Context, handle string, opts platforms.PollOptions) (scope.ProgramData, error) {
	pData := scope.ProgramData{Url: p.handleToURL[handle]}
	id := p.urlToID[handle]
	if id == "" {
		// Ensure map is built at least once
		if _, err := p.ListProgramHandles(ctx, opts); err == nil {
			id = p.urlToID[handle]
			pData.Url = p.handleToURL[handle]
		}
	}
	if id == "" {
		return pData, nil
	}

	res, err := whttp.SendHTTPRequest(&whttp.WHTTPReq{
		Method:  "GET",
		URL:     "https://api.intigriti.com/external/researcher/v1/programs/" + id,
		Headers: []whttp.WHTTPHeader{{Name: "Authorization", Value: "Bearer " + p.token}},
	}, nil)

	if err != nil {
		return pData, err
	}

	retry, responseErr := scopeResponseDisposition(handle, res.StatusCode, res.BodyString)
	if responseErr != nil {
		return pData, responseErr
	}
	if retry {
		select {
		case <-ctx.Done():
			return pData, ctx.Err()
		case <-time.After(2 * time.Second):
			return p.FetchProgramScope(ctx, handle, opts)
		}
	}

	return parseProgramScope(pData.Url, res.BodyString, opts), nil
}

func scopeResponseDisposition(handle string, statusCode int, body string) (retry bool, err error) {
	if statusCode == 401 {
		return false, fmt.Errorf("invalid Intigriti auth token")
	}
	if strings.Contains(body, "Request blocked") {
		return true, nil
	}
	if statusCode != 200 {
		return false, fmt.Errorf("fetching Intigriti scope for %s failed with status %d", handle, statusCode)
	}
	return false, nil
}

func parseProgramScope(programURL, body string, opts platforms.PollOptions) scope.ProgramData {
	pData := scope.ProgramData{Url: programURL}
	offersBounties := false

	allowedCategories := getCategoryIDs(opts.Categories)

	contentArray := gjson.Get(body, "domains.content")
	contentArray.ForEach(func(key, value gjson.Result) bool {
		endpoint := value.Get("endpoint").String()
		categoryID := value.Get("type.id").Int()
		categoryValue := value.Get("type.value").Str
		tierID := value.Get("tier.id").Int()
		tierValue := value.Get("tier.value").Str
		description := value.Get("description").Str

		if tierID != 5 { // Not out-of-scope
			isPaidTarget := tierID > 1 && tierID < 5 && !strings.EqualFold(strings.TrimSpace(tierValue), "No Bounty")
			if isPaidTarget {
				offersBounties = true
			}
			if opts.BountyOnly && !isPaidTarget {
				return true
			}
			if allowedCategories == nil || isInArray(int(categoryID), allowedCategories) {
				pData.InScope = append(pData.InScope, scope.ScopeElement{
					Target:      endpoint,
					Category:    categoryValue,
					Description: strings.ReplaceAll(description, "\n", "  "),
					IsBBP:       isPaidTarget,
				})
			}
		} else {
			pData.OutOfScope = append(pData.OutOfScope, scope.ScopeElement{
				Target:      endpoint,
				Category:    categoryValue,
				Description: strings.ReplaceAll(description, "\n", "  "),
				IsBBP:       false,
			})
		}
		return true
	})

	pData.OffersBounties = &offersBounties
	return pData
}

// Unified categories to the type IDs used in domains.content[].type.id.
var typeIDs = map[string][]int{
	"url":      {1},
	"android":  {2},
	"ios":      {3},
	"cidr":     {4},
	"hardware": {5},
	"other":    {6},
	"wildcard": {7},
}

// A nil return means no filtering, an empty slice means nothing matches.
func getCategoryIDs(input string) []int {
	selected := scope.GetAllStringsForCategories(input)
	if selected == nil {
		return nil
	}

	ids := []int{}
	seen := map[int]bool{}
	for _, raw := range selected {
		for _, id := range typeIDs[scope.NormalizeCategory(raw)] {
			if !seen[id] {
				seen[id] = true
				ids = append(ids, id)
			}
		}
	}
	return ids
}

func isInArray(val int, array []int) bool {
	return slices.Contains(array, val)
}
