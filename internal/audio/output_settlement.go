package audio

func (p *Playback) settledLocked() int64 {
	safe := p.out.safeFrame
	if p.gen.err != nil {
		safe = p.gen.safeFrame
	}
	lo, hi := 0, p.markN
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if p.marks[(p.markHead+mid)%len(p.marks)].frame <= safe {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo == 0 {
		return p.markFloor
	}
	return p.marks[(p.markHead+lo-1)%len(p.marks)].end
}
