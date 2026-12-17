package audio

func (p *Playback) settledLocked() int64 {
	o := p.out
	safe := o.safeFrame
	if p.gen.err != nil {
		safe = p.gen.safeFrame
	}
	// No later account, and no cut or failure that keeps a later safe frame,
	// settles what the playback holds before a device loss's last lost frame
	// (Output.lose).
	if safe > o.lossSafe && o.lostThrough > o.lossSafe && p.landedLocked(o.lostThrough) > p.settledAt(o.lossSafe) {
		safe = o.lossSafe
	}
	return p.settledAt(safe)
}
