package hackerone

import (
	"context"
	"net/url"
	"reflect"
	"strings"
	"testing"

	"github.com/sw33tLie/bbscope/v2/pkg/platforms"
	"github.com/sw33tLie/bbscope/v2/pkg/whttp"
)

func TestProgramDataUsesProgramBountyClassification(t *testing.T) {
	p := NewPoller("user", "token")
	p.bbpSet["coinmate"] = true

	pd := p.programData("coinmate")
	if pd.OffersBounties == nil || !*pd.OffersBounties {
		t.Fatal("expected offers_bounties=true program to be classified as BBP")
	}
	if pd.Url != "https://hackerone.com/coinmate" {
		t.Fatalf("unexpected program URL: %q", pd.Url)
	}
}

func TestIncludeProgramFiltersVisibilityActivityAndBounty(t *testing.T) {
	tests := []struct {
		name            string
		state           string
		submissionState string
		offersBounties  bool
		opts            platforms.PollOptions
		want            bool
	}{
		{name: "public BBP", state: "public_mode", submissionState: "open", offersBounties: true, opts: platforms.PollOptions{PublicOnly: true, BountyOnly: true}, want: true},
		{name: "public VDP excluded from BBP", state: "public_mode", submissionState: "open", offersBounties: false, opts: platforms.PollOptions{PublicOnly: true, BountyOnly: true}, want: false},
		{name: "private BBP excluded from public", state: "soft_launched", submissionState: "open", offersBounties: true, opts: platforms.PollOptions{PublicOnly: true, BountyOnly: true}, want: false},
		{name: "public excluded from private", state: "public_mode", submissionState: "open", offersBounties: true, opts: platforms.PollOptions{PrivateOnly: true}, want: false},
		{name: "private accepted", state: "soft_launched", submissionState: "open", offersBounties: false, opts: platforms.PollOptions{PrivateOnly: true}, want: true},
		{name: "paused excluded", state: "public_mode", submissionState: "paused", offersBounties: true, opts: platforms.PollOptions{}, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := includeProgram(tt.state, tt.submissionState, tt.offersBounties, tt.opts); got != tt.want {
				t.Fatalf("includeProgram() = %t, want %t", got, tt.want)
			}
		})
	}
}

func TestProgramDataLeavesClassificationUnknownWithoutListing(t *testing.T) {
	p := NewPoller("user", "token")

	pd := p.programData("not-listed")
	if pd.OffersBounties != nil {
		t.Fatalf("expected unknown classification, got %t", *pd.OffersBounties)
	}
}

func TestStructuredScopesURLUsesIDCursor(t *testing.T) {
	got, err := url.Parse(structuredScopesURL("test-program", "12345"))
	if err != nil {
		t.Fatal(err)
	}
	if got.Path != "/v1/hackers/programs/test-program/structured_scopes" {
		t.Fatalf("unexpected path: %q", got.Path)
	}
	if got.Query().Get("filter[id__gt]") != "12345" {
		t.Fatalf("unexpected cursor: %q", got.Query().Get("filter[id__gt]"))
	}
	if got.Query().Get("page[size]") != "100" {
		t.Fatalf("unexpected page size: %q", got.Query().Get("page[size]"))
	}
	if got.Query().Has("page[number]") {
		t.Fatal("cursor URL must not use offset pagination")
	}
}

func TestNextScopeCursorRequiresStrictlyIncreasingIntegerIDs(t *testing.T) {
	tests := []struct {
		name    string
		body    string
		cursor  string
		want    string
		wantErr string
	}{
		{
			name:   "advances to last ID",
			body:   `{"data":[{"id":"101"},{"id":"300"}]}`,
			cursor: "100",
			want:   "300",
		},
		{
			name:    "duplicate ID",
			body:    `{"data":[{"id":"101"},{"id":"101"}]}`,
			cursor:  "100",
			wantErr: "did not advance",
		},
		{
			name:    "ID below cursor",
			body:    `{"data":[{"id":"99"}]}`,
			cursor:  "100",
			wantErr: "did not advance",
		},
		{
			name:    "invalid ID",
			body:    `{"data":[{"id":"not-a-number"}]}`,
			cursor:  "100",
			wantErr: "invalid ID",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := nextScopeCursor(tt.body, tt.cursor)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("expected error containing %q, got %v", tt.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Fatalf("got cursor %q, want %q", got, tt.want)
			}
		})
	}
}

func TestFetchProgramScopePaginatesUntilEmptyCursorPage(t *testing.T) {
	p := NewPoller("user", "token")
	var cursors []string
	responses := map[string]string{
		"0": `{"data":[
			{"id":"10","attributes":{"asset_type":"URL","asset_identifier":"https://one.example","eligible_for_submission":true,"eligible_for_bounty":true,"instruction":"one"}},
			{"id":"20","attributes":{"asset_type":"WILDCARD","asset_identifier":"*.two.example","eligible_for_submission":false,"eligible_for_bounty":false,"instruction":"two"}}
		],"links":{"next":"https://example.invalid/offset-page"}}`,
		"20": `{"data":[
			{"id":"30","attributes":{"asset_type":"URL","asset_identifier":"https://three.example","eligible_for_submission":true,"eligible_for_bounty":false,"instruction":"three"}}
		],"links":{"next":null}}`,
		"30": `{"data":[]}`,
	}
	p.sendHTTPRequest = func(req *whttp.WHTTPReq) (*whttp.WHTTPRes, error) {
		parsed, err := url.Parse(req.URL)
		if err != nil {
			t.Fatal(err)
		}
		cursor := parsed.Query().Get("filter[id__gt]")
		cursors = append(cursors, cursor)
		return &whttp.WHTTPRes{StatusCode: 200, BodyString: responses[cursor]}, nil
	}

	got, err := p.FetchProgramScope(context.Background(), "test-program", platforms.PollOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(cursors, []string{"0", "20", "30"}) {
		t.Fatalf("unexpected cursor sequence: %#v", cursors)
	}
	if len(got.InScope) != 2 || got.InScope[0].Target != "https://one.example" || got.InScope[1].Target != "https://three.example" {
		t.Fatalf("unexpected in-scope data: %#v", got.InScope)
	}
	if len(got.OutOfScope) != 1 || got.OutOfScope[0].Target != "*.two.example" {
		t.Fatalf("unexpected out-of-scope data: %#v", got.OutOfScope)
	}
}

func TestFetchProgramScopeRejectsPartialResults(t *testing.T) {
	p := NewPoller("user", "token")
	requests := 0
	p.sendHTTPRequest = func(req *whttp.WHTTPReq) (*whttp.WHTTPRes, error) {
		requests++
		if requests == 1 {
			return &whttp.WHTTPRes{StatusCode: 200, BodyString: `{"data":[{"id":"10","attributes":{"asset_type":"URL","asset_identifier":"https://one.example","eligible_for_submission":true}}]}`}, nil
		}
		return &whttp.WHTTPRes{StatusCode: 400, BodyString: `{"errors":[{"status":400}]}`}, nil
	}

	got, err := p.FetchProgramScope(context.Background(), "test-program", platforms.PollOptions{})
	if err == nil || !strings.Contains(err.Error(), "failed to retrieve complete scope") {
		t.Fatalf("expected incomplete-fetch error, got %v", err)
	}
	if len(got.InScope) != 1 {
		t.Fatalf("expected collected data to be returned alongside error, got %#v", got.InScope)
	}
}
