package cli

import (
	"errors"
	"syscall"
)

func socketIdentity(path string) (string, error) {
	i, e := targetSocketInfo(path)
	if e != nil {
		return "", e
	}
	s, ok := i.Sys().(*syscall.Stat_t)
	if !ok {
		return "", errors.New("socket identity unavailable")
	}
	return identityText(uint64(s.Dev), s.Ino, int64(s.Ctim.Sec), int64(s.Ctim.Nsec)), nil
}
