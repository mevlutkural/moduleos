//go:build !darwin && !linux

package genesis

func CredentialFile(string) (Credential, error) { return Credential{}, ErrCredential }
func CredentialFD(int) (Credential, error)      { return Credential{}, ErrCredential }
