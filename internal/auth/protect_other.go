//go:build !windows

package auth

// Non-Windows state relies on restrictive file permissions rather than encryption.
func protectData(plain []byte) ([]byte, error) {
	return plain, nil
}

func unprotectData(cipher []byte) ([]byte, error) {
	return cipher, nil
}
