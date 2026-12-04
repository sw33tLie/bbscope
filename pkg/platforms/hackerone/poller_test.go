package hackerone

import "testing"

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

func TestProgramDataLeavesClassificationUnknownWithoutListing(t *testing.T) {
	p := NewPoller("user", "token")

	pd := p.programData("not-listed")
	if pd.OffersBounties != nil {
		t.Fatalf("expected unknown classification, got %t", *pd.OffersBounties)
	}
}
