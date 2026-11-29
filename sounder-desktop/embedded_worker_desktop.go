//go:build !android && !ios

package main

import "github.com/getsounder/sounder-worker/workercli"

func runEmbeddedWorker() {
	workercli.Run()
}
