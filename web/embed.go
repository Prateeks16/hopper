// Package web holds Hopper's pages, scripts and styles, packed into the
// program so that there is only one file to copy to another computer.
package web

import "embed"

// The line starting with //go:embed is an instruction to the Go compiler: pack
// these files into the program. The finished hopper.exe then carries its own
// pages. The instruction must sit directly above the variable, with no space
// after the slashes, and it can only reach files in this folder or below it.
// That is why this small package lives here, next to the files.
//
//go:embed *.html static
var Files embed.FS
