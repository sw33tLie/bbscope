package intigriti

import (
	"sort"
	"strings"
	"testing"

	"github.com/sw33tLie/bbscope/v2/pkg/platforms"
)

func TestScopeResponseDisposition(t *testing.T) {
	tests := []struct {
		name       string
		statusCode int
		body       string
		wantRetry  bool
		wantError  string
	}{
		{name: "success", statusCode: 200},
		{name: "blocked response is retried", statusCode: 403, body: "Request blocked", wantRetry: true},
		{name: "invalid token", statusCode: 401, wantError: "invalid Intigriti auth token"},
		{name: "forbidden program", statusCode: 403, wantError: "program/example failed with status 403"},
		{name: "server error", statusCode: 500, wantError: "program/example failed with status 500"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			retry, err := scopeResponseDisposition("program/example", tt.statusCode, tt.body)
			if retry != tt.wantRetry {
				t.Fatalf("retry = %t, want %t", retry, tt.wantRetry)
			}
			if tt.wantError == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantError) {
				t.Fatalf("error = %v, want text %q", err, tt.wantError)
			}
		})
	}
}

func TestGetCategoryIDs(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  []int
	}{
		{"all", "all", nil},
		{"empty", "", nil},
		{"invalid falls back to all", "nonsense", nil},
		{"single", "url", []int{1}},
		{"comma separated", "url,cidr", []int{1, 4}},
		{"spaces and casing", " URL , Wildcard ", []int{1, 7}},
		{"duplicates", "url,url", []int{1}},
		{"invalid ones are ignored", "url,nonsense", []int{1}},
		{"mobile categories", "android,ios", []int{2, 3}},
		{"apple alias", "apple", []int{3}},
		{"device alias", "device", []int{5}},
		{"mobile alias", "mobile", []int{2, 3}},
		{"alias in a list", "mobile,cidr", []int{2, 3, 4}},
		{"unsupported on intigriti", "blockchain", []int{}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := getCategoryIDs(tt.input)
			if tt.want == nil {
				if got != nil {
					t.Fatalf("getCategoryIDs(%q) = %v, want nil (no filtering)", tt.input, got)
				}
				return
			}
			if got == nil {
				t.Fatalf("getCategoryIDs(%q) = nil (no filtering), want %v", tt.input, tt.want)
			}
			sort.Ints(got)
			if len(got) != len(tt.want) {
				t.Fatalf("getCategoryIDs(%q) = %v, want %v", tt.input, got, tt.want)
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Fatalf("getCategoryIDs(%q) = %v, want %v", tt.input, got, tt.want)
				}
			}
		})
	}
}

const mixedBountyScope = `{
	"domains":{"content":[
		{"endpoint":"*.free.example","type":{"id":7,"value":"Wildcard"},"tier":{"id":1,"value":"No Bounty"},"description":"free"},
		{"endpoint":"com.paid.app","type":{"id":2,"value":"Android"},"tier":{"id":2,"value":"Tier 1"},"description":"paid\napp"},
		{"endpoint":"https://paid.example","type":{"id":1,"value":"URL"},"tier":{"id":3,"value":"Tier 2"},"description":"paid web"},
		{"endpoint":"legacy.example","type":{"id":1,"value":"URL"},"tier":{"id":5,"value":"Out of Scope"},"description":"excluded"}
	]}
}`

func TestParseProgramScopePreservesPerTargetBountyEligibility(t *testing.T) {
	got := parseProgramScope("https://example.test/program", mixedBountyScope, platforms.PollOptions{})

	if got.OffersBounties == nil || !*got.OffersBounties {
		t.Fatal("expected mixed-tier program to offer bounties")
	}
	if len(got.InScope) != 3 {
		t.Fatalf("got %d in-scope targets, want 3", len(got.InScope))
	}
	if got.InScope[0].IsBBP {
		t.Fatal("No Bounty target must not be marked bounty-eligible")
	}
	if !got.InScope[1].IsBBP || !got.InScope[2].IsBBP {
		t.Fatal("paid targets must be marked bounty-eligible")
	}
	if got.InScope[1].Description != "paid  app" {
		t.Fatalf("unexpected normalized description: %q", got.InScope[1].Description)
	}
	if len(got.OutOfScope) != 1 || got.OutOfScope[0].IsBBP {
		t.Fatalf("unexpected out-of-scope targets: %#v", got.OutOfScope)
	}
}

func TestParseProgramScopeBountyOnlyExcludesNoBountyTargets(t *testing.T) {
	got := parseProgramScope("https://example.test/program", mixedBountyScope, platforms.PollOptions{BountyOnly: true})

	if len(got.InScope) != 2 {
		t.Fatalf("got %d bounty targets, want 2: %#v", len(got.InScope), got.InScope)
	}
	for _, target := range got.InScope {
		if !target.IsBBP {
			t.Fatalf("bounty-only result contains non-bounty target: %#v", target)
		}
	}
	if len(got.OutOfScope) != 1 {
		t.Fatalf("bounty-only mode must retain exclusions, got %#v", got.OutOfScope)
	}
}

func TestParseProgramScopeCategoryFilterDoesNotChangeProgramClassification(t *testing.T) {
	got := parseProgramScope("https://example.test/program", mixedBountyScope, platforms.PollOptions{Categories: "wildcard"})

	if len(got.InScope) != 1 || got.InScope[0].Target != "*.free.example" {
		t.Fatalf("unexpected filtered targets: %#v", got.InScope)
	}
	if got.InScope[0].IsBBP {
		t.Fatal("filtered No Bounty target must remain non-bounty")
	}
	if got.OffersBounties == nil || !*got.OffersBounties {
		t.Fatal("category filtering must not reclassify the overall program")
	}
}

func TestParseProgramScopeClassifiesNoBountyProgram(t *testing.T) {
	body := `{"domains":{"content":[{"endpoint":"free.example","type":{"id":1,"value":"URL"},"tier":{"id":1,"value":"No Bounty"}}]}}`
	got := parseProgramScope("https://example.test/free", body, platforms.PollOptions{})

	if got.OffersBounties == nil || *got.OffersBounties {
		t.Fatal("expected no-bounty program classification")
	}
	if len(got.InScope) != 1 || got.InScope[0].IsBBP {
		t.Fatalf("unexpected target classification: %#v", got.InScope)
	}
}

func TestIncludeProgramActiveOnly(t *testing.T) {
	tests := []struct {
		name                 string
		statusID             int64
		confidentialityLevel int64
		maxBounty            int64
		opts                 platforms.PollOptions
		want                 bool
	}{
		{name: "open included by default", statusID: 3, confidentialityLevel: 4, want: true},
		{name: "suspended included by default", statusID: 4, confidentialityLevel: 4, want: true},
		{name: "suspended excluded when active only", statusID: 4, confidentialityLevel: 4, opts: platforms.PollOptions{ActiveOnly: true}, want: false},
		{name: "open included when active only", statusID: 3, confidentialityLevel: 4, opts: platforms.PollOptions{ActiveOnly: true}, want: true},
		{name: "closed excluded", statusID: 5, confidentialityLevel: 4, want: false},
		{name: "public excluded from private", statusID: 3, confidentialityLevel: 4, opts: platforms.PollOptions{PrivateOnly: true}, want: false},
		{name: "private included", statusID: 3, confidentialityLevel: 3, opts: platforms.PollOptions{PrivateOnly: true}, want: true},
		{name: "VDP excluded from bounty only", statusID: 3, confidentialityLevel: 4, opts: platforms.PollOptions{BountyOnly: true}, want: false},
		{name: "BBP included in bounty only", statusID: 3, confidentialityLevel: 4, maxBounty: 1000, opts: platforms.PollOptions{BountyOnly: true}, want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := includeProgram(tt.statusID, tt.confidentialityLevel, tt.maxBounty, tt.opts); got != tt.want {
				t.Fatalf("includeProgram() = %t, want %t", got, tt.want)
			}
		})
	}
}
