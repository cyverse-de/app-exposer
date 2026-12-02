package naming

import (
	"regexp"
	"testing"
)

// dnsLabel is the shape Substrate requires of resource names.
var dnsLabel = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)

func TestNames(t *testing.T) {
	const externalID = "0B4B3F6A-5D2E-4C1A-9E77-1F2A3B4C5D6E"
	tests := []struct {
		name string
		got  string
		want string
	}{
		{"actor", Actor(externalID), "a-0b4b3f6a-5d2e-4c1a-9e77-1f2a3b4c5d6e"},
		{"template", Template(externalID), "t-0b4b3f6a-5d2e-4c1a-9e77-1f2a3b4c5d6e"},
		{"atespace", Atespace("alice"), "u-2bd806c97f0e00af1a1f"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.got != tt.want {
				t.Errorf("got %q, want %q", tt.got, tt.want)
			}
			if !dnsLabel.MatchString(tt.got) {
				t.Errorf("%q is not a valid resource name", tt.got)
			}
		})
	}
}

func TestAtespaceDistinguishesUsers(t *testing.T) {
	if Atespace("alice") == Atespace("bob") {
		t.Error("different users share an atespace")
	}
}

func TestIsManaged(t *testing.T) {
	tests := []struct {
		atespace, actor string
		want            bool
	}{
		{Atespace("alice"), Actor("x"), true},
		{"ate-demo-counter", "my-counter-1", false},
		{Atespace("alice"), "my-counter-1", false},
	}
	for _, tt := range tests {
		if got := IsManaged(tt.atespace, tt.actor); got != tt.want {
			t.Errorf("IsManaged(%q, %q) = %v, want %v", tt.atespace, tt.actor, got, tt.want)
		}
	}
}
