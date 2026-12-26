package vaultrecord

import (
	"slices"
	"strings"
)

// WithBlankKeywords swaps a packet's blank keywords for the catalog's. Sidecar
// reads skip blank keywords, so a sidecar can neither add nor remove a blank tag.
func (p PhotoXMPPacket) WithBlankKeywords(catalog []string) PhotoXMPPacket {
	blank := func(name string) bool { return strings.TrimSpace(name) == "" }
	names := slices.DeleteFunc(slices.Clone(p.Keywords), blank)
	for _, name := range catalog {
		if blank(name) {
			names = append(names, name)
		}
	}
	p.Keywords = PhotoXMPKeywords(names)
	return p
}

func (s PhotoXMPSnapshot) WithBlankKeywords(catalog []string) PhotoXMPSnapshot {
	s.Packet = s.Packet.WithBlankKeywords(catalog)
	return s
}

// A legacy -1 carries the catalog rating in memory, but restoring that numeric
// rating in the packet is still an outside edit.
func (f photoAuthoredField) SamePacket(incoming, base PhotoXMPPacket) bool {
	if f.Bit == PhotoConfirmedRating && base.LegacyReject && !incoming.LegacyReject {
		return false
	}
	return f.Equal(&incoming.PhotoAuthored, &base.PhotoAuthored)
}
