//go:build turnspike

package main

import "syscall"

// Keep chromedp's Linux default, which a custom process group replaces: Chrome
// must not outlive a killed command.
func init() { browserAttr.Pdeathsig = syscall.SIGKILL }
