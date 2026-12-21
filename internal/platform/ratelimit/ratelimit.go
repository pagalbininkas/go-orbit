// Package ratelimit sets up go-x/ratelimit token buckets the way Orbit uses
// them: rates per minute or per interval, on the application clock, with a
// bounded number of keys.
package ratelimit

import (
	"time"

	"github.com/aurimasniekis/go-x/ratelimit"
)

// MaxKeys is the number of keys a bucket tracks. When it is full and no key
// has refilled completely, new keys share one overflow entry, so a spray of
// new keys never resets a lockout.
const MaxKeys = 100_000

// Bucket is a keyed token bucket.
type Bucket = ratelimit.Bucket

// New creates a bucket allowing `perMinute` sustained events per key with
// `burst` (at least 1).
func New(perMinute, burst int, now func() time.Time) *Bucket {
	return bucket(float64(perMinute)/60, burst, now)
}

// NewEvery creates a bucket that refills one token every interval, with burst
// (for rates slower than one per minute). A zero interval never refills.
func NewEvery(every time.Duration, burst int, now func() time.Time) *Bucket {
	var perSec float64
	if every > 0 {
		perSec = 1 / every.Seconds()
	}
	return bucket(perSec, burst, now)
}

func bucket(perSec float64, burst int, now func() time.Time) *Bucket {
	return ratelimit.NewBucket(perSec, max(burst, 1), ratelimit.WithClock(now), ratelimit.WithMaxKeys(MaxKeys))
}
