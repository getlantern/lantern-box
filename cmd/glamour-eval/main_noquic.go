//go:build !with_quic

package main

import (
	"fmt"
	"os"
)

// glamour-eval dials through hysteria2x, which builds only with with_quic.
func main() {
	fmt.Fprintln(os.Stderr, "glamour-eval: built without the with_quic tag, so without hysteria2x; build it with -tags with_quic")
	os.Exit(2)
}
