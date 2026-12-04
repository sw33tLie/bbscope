package immunefi

import "testing"

func TestScopeURL(t *testing.T) {
	tests := []struct {
		name   string
		handle string
		want   string
	}{
		{
			name:   "program information URL",
			handle: "https://immunefi.com/bug-bounty/gmx/information/",
			want:   "https://immunefi.com/bug-bounty/gmx/scope/",
		},
		{
			name:   "non-standard handle",
			handle: "https://immunefi.com/bug-bounty/gmx/",
			want:   "https://immunefi.com/bug-bounty/gmx/",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := scopeURL(tt.handle); got != tt.want {
				t.Fatalf("scopeURL(%q) = %q, want %q", tt.handle, got, tt.want)
			}
		})
	}
}
