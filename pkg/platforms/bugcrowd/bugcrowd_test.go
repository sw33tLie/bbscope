package bugcrowd

import (
	"strings"
	"testing"

	"github.com/PuerkitoBio/goquery"
	"github.com/sw33tLie/bbscope/v2/pkg/scope"
)

func TestNormalizeBugcrowdHandle(t *testing.T) {
	tests := map[string]string{
		"/engagements/example":                             "/engagements/example",
		"https://bugcrowd.com/engagements/example":         "/engagements/example",
		"https://bugcrowd.com/engagements/example?foo=bar": "/engagements/example?foo=bar",
		"bugcrowd.com/engagements/example":                 "/engagements/example",
	}

	for input, want := range tests {
		if got := normalizeBugcrowdHandle(input); got != want {
			t.Fatalf("normalizeBugcrowdHandle(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestEngagementBriefEndpointSelectsMatchingDataAttribute(t *testing.T) {
	html := `<html><body>
		<div data-api-endpoints='{"navigationApi":{"path":"/wrong"}}'></div>
		<div data-react-class="ResearcherEngagementBrief" data-api-endpoints='{"unrelatedApi":{"path":"/also-wrong"}}'></div>
		<footer data-api-endpoints='{"engagementBriefApi":{"getBriefVersionDocument":"/engagements/example/brief/42"}}'></footer>
	</body></html>`
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(html))
	if err != nil {
		t.Fatal(err)
	}

	got := engagementBriefEndpoint(doc)
	if got != "/engagements/example/brief/42" {
		t.Fatalf("got endpoint %q", got)
	}
}

func TestEngagementBriefEndpointPrefersResearcherBrief(t *testing.T) {
	html := `<html><body>
		<div data-react-class="ResearcherEngagementBrief" data-api-endpoints='{"engagementBriefApi":{"getBriefVersionDocument":"/preferred"}}'></div>
		<footer data-api-endpoints='{"engagementBriefApi":{"getBriefVersionDocument":"/fallback"}}'></footer>
	</body></html>`
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(html))
	if err != nil {
		t.Fatal(err)
	}

	if got := engagementBriefEndpoint(doc); got != "/preferred" {
		t.Fatalf("got endpoint %q", got)
	}
}

func TestEngagementBriefEndpointReturnsEmptyWhenUnavailable(t *testing.T) {
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(`<div data-api-endpoints='{"otherApi":{"path":"/wrong"}}'></div>`))
	if err != nil {
		t.Fatal(err)
	}

	if got := engagementBriefEndpoint(doc); got != "" {
		t.Fatalf("got endpoint %q, want empty", got)
	}
}

func TestAppendScopeFromEngagementJSONFiltersCategories(t *testing.T) {
	body := `{"data":{"scope":[
		{"inScope":true,"targets":[
			{"name":"Android app","uri":"com.example.app","category":"mobile-application-android","description":"app"},
			{"name":"Website","uri":"https://example.com","category":"website","description":"web"}
		]},
		{"inScope":false,"targets":[
			{"name":"Old Android app","uri":"com.example.old","category":"mobile-application-android","description":"old"},
			{"name":"Old website","uri":"https://old.example.com","category":"website","description":"old web"}
		]}
	]}}`
	pData := scope.ProgramData{}

	appendScopeFromEngagementJSON(body, "android", &pData)

	if len(pData.InScope) != 1 || pData.InScope[0].Target != "com.example.app" {
		t.Fatalf("unexpected in-scope result: %#v", pData.InScope)
	}
	if len(pData.OutOfScope) != 1 || pData.OutOfScope[0].Target != "com.example.old" {
		t.Fatalf("unexpected out-of-scope result: %#v", pData.OutOfScope)
	}
}

func TestChooseBugcrowdTargetPreservesWildcardDisplayText(t *testing.T) {
	if got := chooseBugcrowdTarget("*.canva-apps.com", "https://canva.com/developers"); got != "*.canva-apps.com" {
		t.Fatalf("got %q", got)
	}
}

func TestChooseBugcrowdTargetUsesLinkedURIForGenericLabel(t *testing.T) {
	if got := chooseBugcrowdTarget("Production login", "https://login.example.com"); got != "https://login.example.com" {
		t.Fatalf("got %q", got)
	}
}
