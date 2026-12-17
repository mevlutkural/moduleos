//go:build !darwin && !linux

package genesis

import "os"

func CredentialFile(string) (Credential, error) { return Credential{}, ErrCredential }
func CredentialFD(int) (Credential, error)      { return Credential{}, ErrCredential }

func OpenEvidence(string) (*os.File, int64, error) { return nil, 0, ErrEvidence }
