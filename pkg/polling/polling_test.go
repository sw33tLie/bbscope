package polling

import (
	"testing"

	"github.com/sw33tLie/bbscope/v2/pkg/scope"
)

func TestIsBugBountyProgram(t *testing.T) {
	tests := []struct {
		name string
		data scope.ProgramData
		want bool
	}{
		{
			name: "program-level classification without targets",
			data: scope.ProgramData{OffersBounties: boolPointer(true)},
			want: true,
		},
		{
			name: "authoritative program classification overrides target",
			data: scope.ProgramData{
				OffersBounties: boolPointer(false),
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

func boolPointer(value bool) *bool {
	return &value
}
