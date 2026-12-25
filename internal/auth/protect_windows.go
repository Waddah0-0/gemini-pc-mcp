//go:build windows

package auth

import (
	"fmt"
	"math"
	"unsafe"

	"golang.org/x/sys/windows"
)

// protectData encrypts bytes using Windows DPAPI bound to the current user account.
func protectData(plain []byte) ([]byte, error) {
	if len(plain) == 0 {
		return nil, nil
	}
	if len(plain) > math.MaxUint32 {
		return nil, fmt.Errorf("CryptProtectData: input too large (%d bytes)", len(plain))
	}
	in := windows.DataBlob{
		Size: uint32(len(plain)),
		Data: &plain[0],
	}
	var out windows.DataBlob
	if err := windows.CryptProtectData(&in, nil, nil, 0, nil, windows.CRYPTPROTECT_UI_FORBIDDEN, &out); err != nil {
		return nil, fmt.Errorf("CryptProtectData: %w", err)
	}
	defer windows.LocalFree(windows.Handle(unsafe.Pointer(out.Data)))

	res := make([]byte, out.Size)
	copy(res, unsafe.Slice(out.Data, out.Size))
	return res, nil
}

// unprotectData decrypts bytes encrypted with Windows DPAPI and zeroes the DPAPI buffer before freeing.
func unprotectData(cipher []byte) ([]byte, error) {
	if len(cipher) == 0 {
		return nil, nil
	}
	if len(cipher) > math.MaxUint32 {
		return nil, fmt.Errorf("CryptUnprotectData: input too large (%d bytes)", len(cipher))
	}
	in := windows.DataBlob{
		Size: uint32(len(cipher)),
		Data: &cipher[0],
	}
	var out windows.DataBlob
	if err := windows.CryptUnprotectData(&in, nil, nil, 0, nil, windows.CRYPTPROTECT_UI_FORBIDDEN, &out); err != nil {
		return nil, fmt.Errorf("CryptUnprotectData: %w", err)
	}
	defer func() {
		if out.Data != nil && out.Size > 0 {
			clear(unsafe.Slice(out.Data, out.Size))
		}
		_, _ = windows.LocalFree(windows.Handle(unsafe.Pointer(out.Data)))
	}()

	res := make([]byte, out.Size)
	copy(res, unsafe.Slice(out.Data, out.Size))
	return res, nil
}
