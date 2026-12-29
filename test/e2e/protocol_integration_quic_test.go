//go:build with_quic

package e2e

import "testing"

func TestProtocolIntegrationHysteria2X(t *testing.T) {
	runProtocolIntegration(t, protocolPair{network: "udp", cancelHandshake: true,
		in:  `{"type":"hysteria2","tag":"in","listen":"127.0.0.1","listen_port":%d,"users":[{"password":"pw"}],"tls":{"enabled":true,"insecure":true}}`,
		out: `{"type":"hysteria2x","server":"127.0.0.1","server_port":%d,"password":"pw","tls":{"enabled":true,"server_name":"example.com","insecure":true}}`})
}
