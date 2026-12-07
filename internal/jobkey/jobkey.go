package jobkey

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

const maxQueryID = 64

func Operation(idempotencyKey, run string) (key, queryID string) {
	key = idempotencyKey
	if run != "" {
		key += "-" + run
	}
	queryID = key
	if len(queryID) > maxQueryID {
		sum := sha256.Sum256([]byte(queryID))
		queryID = strings.TrimRight(queryID[:maxQueryID-17], "-_") +
			"-" + hex.EncodeToString(sum[:])[:16]
	}
	return key, queryID
}
