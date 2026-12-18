//go:build !darwin && !linux

package genesis

import "os"

func CredentialFile(string) (Credential, error) { return Credential{}, ErrCredential }
func CredentialFD(int) (Credential, error)      { return Credential{}, ErrCredential }

func LockEvidence(*os.File) error                            { return ErrEvidence }
func EvidenceID(*os.File) string                             { return "" }
func OpenRecoveryEvidence(string) (*RecoveryEvidence, error) { return nil, ErrEvidence }
func OpenEvidence(string) (*os.File, int64, error)           { return nil, 0, ErrEvidence }
