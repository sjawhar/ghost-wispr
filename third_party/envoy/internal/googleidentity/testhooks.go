//go:build cipher_test_backoff

package googleidentity

import "time"

func StretchBoundsForTest(d time.Duration) {
	probeTimeout = max(probeTimeout, d)
	tokenTimeout = max(tokenTimeout, d)
}
