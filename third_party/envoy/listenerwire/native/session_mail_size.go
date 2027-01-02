package native

// SessionMailPageSize is the length of the answer to requestID that holds p.
func SessionMailPageSize(requestID string, p SessionMailPage) (int, error) {
	raw, err := EncodeSessionMailAnswer(SessionCallAnswer[SessionMailPage]{RequestID: requestID, Result: &p})
	return len(raw), err
}

// PageSize is what c adds to a page under logID, with its comma.
func (c SessionMailCopy) PageSize(logID string) int {
	return withComma(c.json(newMarkObject(), logID))
}

// PageSize is what c adds to a page under logID, with its comma.
func (c SessionGivenCopy) PageSize(logID string) int {
	return withComma(c.json(newMarkObject().number("given_at", c.GivenAt), logID))
}

// PageSize is what g adds to a page, with its comma.
func (g SessionMailPageGap) PageSize() int {
	return withComma(g.object().bytes())
}

func withComma(item []byte) int {
	return len(item) + len(",")
}
