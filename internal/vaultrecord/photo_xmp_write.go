package vaultrecord

// KeepReadable gives each field this packet could not read the value of the last
// settled packet that could, so a later removal compares with a real ancestor.
func (p PhotoXMPPacket) KeepReadable(old *PhotoXMPSync) PhotoXMPPacket {
	if old == nil {
		return p
	}
	return p.KeepUnreadable(old.Settled.Packet)
}

// KeepUnreadable retains comparison evidence for properties this packet cannot
// read. A rating of -1 supplies new rejection evidence while keeping the rating.
func (p PhotoXMPPacket) KeepUnreadable(base PhotoXMPPacket) PhotoXMPPacket {
	keep := p.Ignored &^ base.Ignored
	p.PhotoAuthored = PhotoXMPOverlay(p.PhotoAuthored, base.PhotoAuthored, keep)
	p.Present = p.Present&^keep | base.Present&keep
	if p.Ignored&PhotoConfirmedRating != 0 && !p.LegacyReject {
		p.LegacyReject = base.LegacyReject
	}
	if keep&PhotoConfirmedRotation != 0 {
		p.Rotation, p.Orientation = base.Rotation, base.Orientation
	}
	p.Ignored &^= keep
	return p
}
