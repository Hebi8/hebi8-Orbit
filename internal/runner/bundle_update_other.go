//go:build !darwin

package runner

import "errors"

func startBundleUpdateHelper(_, _ string) error {
	return errors.New("app bundle updates require macOS")
}

func RunBundleUpdateHelper() error {
	return errors.New("app bundle updates require macOS")
}
