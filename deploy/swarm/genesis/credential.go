package genesis

import (
	"errors"
	"fmt"
	"io"
	"os"
)

var ErrCredential = errors.New("rehearsal_credential_invalid")
var ErrEvidence = errors.New("evidence_file_invalid")

// RecoveryEvidence is the locked original transcript of a dead controller. Only
// OpenRecoveryEvidence makes one. Close it when the recovery has finished.
type RecoveryEvidence struct{ f *os.File }

func (e *RecoveryEvidence) Close() error { return e.f.Close() }

// EvidenceID makes a transcript writer or reader part of the transcript key.
func (e *RecoveryEvidence) EvidenceID() string { return EvidenceID(e.f) }

var ErrEvidenceHeld = errors.New("evidence_in_use")

// Credential has no public plaintext getter and redacts normal formatting/JSON.
type Credential struct{ value string }

func (Credential) Format(s fmt.State, _ rune)   { _, _ = io.WriteString(s, "[redacted]") }
func (Credential) MarshalJSON() ([]byte, error) { return []byte(`"[redacted]"`), nil }
