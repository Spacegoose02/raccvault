//go:build !windows

package main

import "fmt"

// The icon, manifest and version details in rsrc_windows_*.syso come from
// winres/winres.json:
//
//go:generate go run github.com/tc-hib/go-winres@v0.3.3 make --in winres/winres.json --arch amd64,arm64

func main() {
	fmt.Println("RaccVault Sync is a Windows app. Build it with GOOS=windows, or use raccvault-sync here.")
}
