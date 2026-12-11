package adapter

// UnboundedCredentialsFn returns the SOCKS5 username and password an Unbounded
// consumer offers its egress on each dial; empty means none. The unbounded
// outbound reads it from the context's service registry, where
// clientcontext's Injector.Install puts it.
//
// The credentials carry client info, so neither the function nor anything
// that reads it may log them. They travel inside the tunnel to the egress and
// must never be sent on a volunteer's direct exit.
type UnboundedCredentialsFn func() (user, pass string)
