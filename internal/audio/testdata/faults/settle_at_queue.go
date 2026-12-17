package audio

func (p *Playback) settledLocked() int64 { return p.taken + int64(p.pending) }
