package genesis

import (
	"errors"
	"fmt"
	"io"
)

var ErrCredential = errors.New("rehearsal_credential_invalid")
var ErrEvidence = errors.New("evidence_file_invalid")

// Credential has no public plaintext getter and redacts normal formatting/JSON.
type Credential struct{ value string }

func (Credential) Format(s fmt.State, _ rune)   { _, _ = io.WriteString(s, "[redacted]") }
func (Credential) MarshalJSON() ([]byte, error) { return []byte(`"[redacted]"`), nil }
