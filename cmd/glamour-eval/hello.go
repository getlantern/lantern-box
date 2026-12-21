package main

import "os"

// plainClientHelloEnv is the switch for quic-go's ClientHello scrambling,
// which cuts the ClientHello in the middle of the SNI. The quic-go under
// hysteria2x reads it each time it starts a client connection.
const plainClientHelloEnv = "QUIC_GO_DISABLE_CLIENTHELLO_SCRAMBLING"

// plainClientHello turns off the QUIC stack's SNI cutting for the whole
// process. The cut alone evades the GFW (glamour DESIGN §8.1, §4.8), so with
// it on the unshaped control would pass in China and every run would
// measure glamour on top of an evasion already present (§19.4). Chrome
// parroting, the other one, is already off in hysteria2x.
//
// quic-go takes it only from the environment, process-wide, which is
// acceptable here because glamour-eval is a process of its own. It is the
// harness's one QUIC-stack knob: when hysteria2x moves to photon, which
// carries such settings per connection, this is the only place to change.
func plainClientHello() {
	os.Setenv(plainClientHelloEnv, "1")
}
