package id

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
)

func New() string {
	buf := make([]byte, 16)
	_, _ = rand.Read(buf)
	return hex.EncodeToString(buf)
}

// Keyed is the id drawn from key alone: the first 32 hex characters of key's SHA-256, the length of
// a New, so every envelope built from one key carries one event id. Where several listeners publish
// one message under one message id, the stream keeps the first copy that reaches it, and the lines of
// every listener that sent one name the event id the stream holds.
func Keyed(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:16])
}
