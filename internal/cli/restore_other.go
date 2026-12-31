//go:build !linux

package cli

import "errors"

func startDatabase(string) (func() error, error) { return nil, errors.New("a Hub runs on Linux only") }

func replaceFile(string, string) error { return errors.New("a Hub runs on Linux only") }
