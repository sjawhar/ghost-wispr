package dispatch

// Item is one Dispatch item read by a voice function.
type Item struct {
	Kind   string `json:"kind"`
	Ref    string `json:"ref"`
	Title  string `json:"title"`
	Status string `json:"status"`
	Text   string `json:"text"`
}

// Person is an existing Dispatch person available as an ask recipient.
type Person struct {
	Name  string `json:"name"`
	Email string `json:"email"`
}

// NewIssue is an issue the Pi creates in Dispatch.
type NewIssue struct {
	Project string `json:"project"`
	Title   string `json:"title"`
	Body    string `json:"body"`
	Parent  string `json:"parent"`
	Actor   string `json:"actor"`
}

// NewAsk is an ask the Pi opens in Dispatch.
type NewAsk struct {
	Text    string `json:"text"`
	AskedOf string `json:"asked_of"`
	Actor   string `json:"actor"`
}

// Created is Dispatch's identity for a newly created item. A write may return
// this identity with an error when creation succeeded but its result is unconfirmed.
type Created struct {
	ID   string `json:"id"`
	Key  string `json:"key"`
	Link string `json:"link"`
}

// Refusal is a non-success Dispatch answer without its body text.
type Refusal struct {
	Status int
	Code   string
}
