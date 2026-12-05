package polling

import (
	"context"
	"errors"
	"testing"

	"github.com/sw33tLie/bbscope/v2/pkg/platforms"
	"github.com/sw33tLie/bbscope/v2/pkg/scope"
)

type fetchErrorPoller struct {
	programURL string
}

func (fetchErrorPoller) Name() string { return "test" }

func (fetchErrorPoller) Authenticate(context.Context, platforms.AuthConfig) error { return nil }

func (fetchErrorPoller) ListProgramHandles(context.Context, platforms.PollOptions) ([]string, error) {
	return []string{"failed-program"}, nil
}

func (p fetchErrorPoller) FetchProgramScope(context.Context, string, platforms.PollOptions) (scope.ProgramData, error) {
	return scope.ProgramData{Url: p.programURL}, errors.New("temporary fetch failure")
}

func TestFailedFetchWithKnownURLRemainsPresent(t *testing.T) {
	programURL := "https://example.test/program"
	polledURLs, changes, errs := processProgramsConcurrently(
		context.Background(), fetchErrorPoller{programURL: programURL}, []string{"failed-program"},
		platforms.PollOptions{}, nil, map[string]bool{}, false, 1, nil, nopLogger{}, nil,
	)

	if len(errs) != 1 {
		t.Fatalf("got %d errors, want 1", len(errs))
	}
	if len(changes) != 0 {
		t.Fatalf("failed fetch produced changes: %#v", changes)
	}
	if len(polledURLs) != 1 || polledURLs[0] != programURL {
		t.Fatalf("polled URLs = %#v, want the known program URL", polledURLs)
	}
}

func TestFailedFetchWithoutKnownURLIsNotInvented(t *testing.T) {
	polledURLs, _, errs := processProgramsConcurrently(
		context.Background(), fetchErrorPoller{}, []string{"failed-program"},
		platforms.PollOptions{}, nil, map[string]bool{}, false, 1, nil, nopLogger{}, nil,
	)

	if len(errs) != 1 {
		t.Fatalf("got %d errors, want 1", len(errs))
	}
	if len(polledURLs) != 0 {
		t.Fatalf("polled URLs = %#v, want none without a known URL", polledURLs)
	}
}

func TestIsBugBountyProgram(t *testing.T) {
	tests := []struct {
		name string
		data scope.ProgramData
		want bool
	}{
		{
			name: "program-level classification without targets",
			data: scope.ProgramData{OffersBounties: new(true)},
			want: true,
		},
		{
			name: "authoritative program classification overrides target",
			data: scope.ProgramData{
				OffersBounties: new(false),
				InScope:        []scope.ScopeElement{{Target: "example.com", IsBBP: true}},
			},
			want: false,
		},
		{
			name: "legacy target-level classification",
			data: scope.ProgramData{
				InScope: []scope.ScopeElement{{Target: "example.com", IsBBP: true}},
			},
			want: true,
		},
		{
			name: "vulnerability disclosure program",
			data: scope.ProgramData{},
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isBugBountyProgram(tt.data); got != tt.want {
				t.Fatalf("isBugBountyProgram() = %t, want %t", got, tt.want)
			}
		})
	}
}
