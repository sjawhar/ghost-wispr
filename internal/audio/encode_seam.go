package audio

import "context"

// Encoder saves an ordinary session's raw recording at rawPath, captured at
// sampleRate, under name (without its extension) in the audio directory, and
// returns the saved file (defaultEncode).
type Encoder func(ctx context.Context, rawPath, name string, sampleRate int) (string, error)

// WrapEncode makes the recorder save through wrap(next), where next is the
// encoder it used until now. A test holds a session end inside the save of
// its closed recording this way: a real encode can take a minute and more
// (encodeTimeout). Call it before any session ends; until it is called,
// nothing changes.
func (r *Recorder) WrapEncode(wrap func(next Encoder) Encoder) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.encode = wrap(r.encode)
}
