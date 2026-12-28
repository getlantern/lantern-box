//go:build !linux && !darwin

package main

import "net"

// canSeePeerClose is false: this platform has no way to see a peer's close
// without reading.
const canSeePeerClose = false

func peerGone(net.Conn) bool { return false }
