package session

import (
	"slices"
	"sync"

	"github.com/sjawhar/ghost-wispr/internal/meeting"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// heldWord is a word in the manager's keeping: the meeting it placed the word
// in when it took the word's result (placeLocked), and the carry of that
// result, which a LostFact hands back so the voice can time the word.
type heldWord struct {
	transcribe.Word
	owner meeting.Owner
	carry any
}

// plainWords returns the words of held, without their owners.
func plainWords(held []heldWord) []transcribe.Word {
	if len(held) == 0 {
		return nil
	}
	words := make([]transcribe.Word, len(held))
	for i := range held {
		words[i] = held[i].Word
	}
	return words
}

// UtteranceBuffer accumulates words from multiple is_final Deepgram messages
// until speech_final signals the utterance is complete, each with the owner
// the manager placed it in. All methods are safe for concurrent use.
type UtteranceBuffer struct {
	mu    sync.Mutex
	words []heldWord
}

// NewUtteranceBuffer creates an empty utterance buffer.
func NewUtteranceBuffer() *UtteranceBuffer {
	return &UtteranceBuffer{}
}

// Add appends words from an is_final message to the buffer.
func (b *UtteranceBuffer) Add(words []heldWord) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.words = append(b.words, words...)
}

// Words returns a copy of the current buffer's words without clearing it.
// Returns nil if the buffer is empty.
func (b *UtteranceBuffer) Words() []transcribe.Word {
	b.mu.Lock()
	defer b.mu.Unlock()
	return plainWords(b.words)
}

// Flush returns all accumulated words and resets the buffer.
// Returns nil if the buffer is empty.
func (b *UtteranceBuffer) Flush() []heldWord {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.words) == 0 {
		return nil
	}
	out := b.words
	b.words = nil
	return out
}

// PutBack returns words a Flush took to the front of the buffer, ahead of
// any words added since.
func (b *UtteranceBuffer) PutBack(words []heldWord) {
	if len(words) == 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.words = append(slices.Clone(words), b.words...)
}

// Decide gives every word whose owner is still undecided to session: the
// fact the manager appends as they move decides their epoch (a start's
// Started, or a Settled).
func (b *UtteranceBuffer) Decide(session string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for i := range b.words {
		if b.words[i].owner.Kind == meeting.Undecided {
			b.words[i].owner = meeting.Owner{Kind: meeting.Decided, Session: session}
		}
	}
}

// Len returns the number of words currently in the buffer.
func (b *UtteranceBuffer) Len() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.words)
}
