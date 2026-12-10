package clientcontext

import (
	"encoding/json"

	lAdapter "github.com/getlantern/lantern-box/adapter"
)

// unboundedCredentials returns the SOCKS5 credentials that carry the client's
// info to the Unbounded egress: the device ID as username and the ClientInfo
// JSON, as the client-info frame marshals it, as password. It returns nil
// when getInfo is nil, and its credentials are empty when getInfo reports no
// client.
func unboundedCredentials(getInfo GetClientInfoFn) lAdapter.UnboundedCredentialsFn {
	if getInfo == nil {
		return nil
	}
	return func() (string, string) {
		info := getInfo()
		if info == (ClientInfo{}) {
			return "", ""
		}
		pass, err := json.Marshal(info)
		if err != nil {
			return "", ""
		}
		return info.DeviceID, string(pass)
	}
}
