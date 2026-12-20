//go:build !unix

package journal

import (
	"errors"
	"os"
)

var errUnsupportedPlatform = errors.New("journal: file journal requires a unix platform")

func platformSupported() error { return errUnsupportedPlatform }

func lockExclusive(*os.File) error { return errUnsupportedPlatform }

func unlock(*os.File) error { return errUnsupportedPlatform }
