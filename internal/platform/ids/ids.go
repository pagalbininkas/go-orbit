// Package ids generates stable, prefixed, lexicographically sortable
// identifiers (prefix + "_" + 26-char lowercase ULID).
package ids

import (
	"fmt"
	"strings"
	"time"

	"github.com/aurimasniekis/go-x/ulid"
)

// Prefixes for every identified entity. Prefixes are part of the public API
// contract and must never change once released.
const (
	User         = "usr"
	Session      = "ses"
	APIToken     = "tok"
	OIDCLink     = "oil"
	Request      = "req"
	Job          = "job"
	Audit        = "aud"
	Event        = "evt"
	Item         = "itm"
	Attachment   = "att"
	LabelKey     = "lbk"
	View         = "viw"
	ViewFolder   = "vfd"
	Reminder     = "rem"
	Person       = "per"
	Rule         = "rul"
	Delivery     = "dlv"
	CalAccount   = "cal"
	PushSub      = "psh"
	TelegramLink = "tgl"
	Setting      = "set"
	Notification = "ntf"
	PulseEvent   = "pev"
	OAuthClient  = "ocl" // OAuth client (dynamic, metadata document or static)
	OAuthGrant   = "oag" // OAuth grant: one connected app
	OAuthToken   = "oat" // OAuth access or refresh token row
	UploadLink   = "upl" // single-use upload link for one file
)

// generator is shared by the whole process, so ids of one millisecond
// increase in creation order even when callers interleave times (a frozen
// clock and the real clock).
var generator = ulid.NewGenerator()

// New returns a new identifier with the given prefix.
func New(prefix string) string {
	return NewAt(prefix, time.Now())
}

// NewAt returns a new identifier whose time component is t. Ids with the
// same millisecond are strictly increasing in the order they are created
// (while that millisecond is among the 4096 most recently used).
func NewAt(prefix string, t time.Time) string {
	return prefix + "_" + strings.ToLower(generator.NewAt(t).String())
}

// Valid reports whether s is a well-formed identifier with the given prefix.
func Valid(prefix, s string) bool {
	p, rest, ok := strings.Cut(s, "_")
	if !ok || p != prefix || len(rest) != 26 {
		return false
	}
	_, err := ulid.Parse(rest)
	return err == nil
}

// Prefix returns the prefix of an identifier.
func Prefix(s string) string {
	p, _, _ := strings.Cut(s, "_")
	return p
}

// Must validates s against prefix and returns an error describing the problem.
func Must(prefix, s string) error {
	if !Valid(prefix, s) {
		return fmt.Errorf("invalid %s identifier", prefix)
	}
	return nil
}
