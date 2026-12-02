// Package naming derives Substrate resource names from an analysis's identity.
package naming

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// Prefixes mark Substrate resources as the operator's, so they can be told
// apart from other tenants' in cluster-wide listings.
const (
	AtespacePrefix = "u-"
	ActorPrefix    = "a-"
	TemplatePrefix = "t-"
)

// atespaceHashLen keeps atespace names short while making collisions between
// users vanishingly unlikely (80 bits).
const atespaceHashLen = 20

// Atespace is the per-user atespace. User IDs aren't valid resource names, so
// the name is a hash of the ID.
func Atespace(userID string) string {
	sum := sha256.Sum256([]byte(userID))
	return AtespacePrefix + hex.EncodeToString(sum[:])[:atespaceHashLen]
}

// Actor is the actor that runs the analysis with the given external ID.
func Actor(externalID string) string {
	return ActorPrefix + strings.ToLower(externalID)
}

// Template is the actor template built for the analysis with the given
// external ID.
func Template(externalID string) string {
	return TemplatePrefix + strings.ToLower(externalID)
}

// IsManaged reports whether an actor in atespace was created by the operator.
func IsManaged(atespace, actor string) bool {
	return strings.HasPrefix(atespace, AtespacePrefix) && strings.HasPrefix(actor, ActorPrefix)
}
