//go:build !android && !ios

package main

import "github.com/tk103331/sounder-worker/workercli"

func runEmbeddedWorker() {
	workercli.Run()
}
