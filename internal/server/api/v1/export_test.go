package v1

import (
	"testing"
	"time"
)

// Limits shortens what a request that changes an upstream may take.
func Limits(t *testing.T, decide, bulk time.Duration) {
	d, b := decideLimit, bulkLimit
	decideLimit, bulkLimit = decide, bulk
	t.Cleanup(func() { decideLimit, bulkLimit = d, b })
}
