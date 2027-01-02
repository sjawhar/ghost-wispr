//go:build !unix && !windows

package cipherclient

import (
	"errors"
	"os"
)

var errSignInFileUnsupported = errors.New("this platform cannot lock and identify sign-in files")

func lockSignInFile(*os.File) error { return errSignInFileUnsupported }

func signInFileID(*os.File, os.FileInfo) (string, error) { return "", errSignInFileUnsupported }
