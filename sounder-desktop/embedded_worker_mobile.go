//go:build android || ios

package main

import "log"

func runEmbeddedWorker() {
	log.Println("Embedded Worker mode is unavailable on mobile")
}
