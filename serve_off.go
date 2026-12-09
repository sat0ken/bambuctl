//go:build !serve

package main

import "errors"

// This build leaves serve out: the client commands need neither its
// database nor Discord. Build with -tags serve to have it.

const serveUsage = ""

func runServe([]string) error {
	return errors.New("このバイナリには serve が入っていません。リリースの bambuctl-serve を使うか、go build -tags serve でビルドしてください")
}
