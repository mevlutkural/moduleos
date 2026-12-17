package genesis

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
)

func canonicalLabReceipt(r LabReceipt) []byte { r.Signature = ""; b, _ := json.Marshal(r); return b }
func verifyLabSignature(r LabReceipt, pub string) bool {
	p, ok := publicKey(pub)
	s, e := base64.StdEncoding.DecodeString(r.Signature)
	return ok && e == nil && ed25519.Verify(p, canonicalLabReceipt(r), s)
}
func labActionKnown(a LabAction) bool {
	if labReadOnly(a) {
		return true
	}
	switch a {
	case LabPrepareMarker, LabControlKill, LabControlTerm, LabMarkerSeed, LabMarkerCleanup, LabForeignCreate, LabForeignRemove:
		return true
	}
	return false
}
func (a *LabAgent) boundEnvelope(r LabReceipt) labEnvelope {
	if h, ok := a.backend.(*labHost); ok && h.native != nil {
		r.Collector = h.collector
		r.Signature = base64.StdEncoding.EncodeToString(ed25519.Sign(h.native.key, canonicalLabReceipt(r)))
	}
	return encodeLabEnvelope(a.key.value, r)
}
