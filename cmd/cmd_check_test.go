package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	lbox "github.com/getlantern/lantern-box"
)

// check, which a SIGHUP reload runs first, refuses a glamour outbound whose
// spec a box would only disable, and accepts a good one.
func TestCheckRefusesBadGlamourSpec(t *testing.T) {
	prev := globalCtx
	globalCtx = lbox.BaseContext()
	t.Cleanup(func() { globalCtx = prev })
	write := func(spec string) string {
		p := filepath.Join(t.TempDir(), "config.json")
		cfg := `{"log":{"level":"panic"},"outbounds":[{"type":"glamour","tag":"shape","spec":` + spec + `}]}`
		require.NoError(t, os.WriteFile(p, []byte(cfg), 0o600))
		return p
	}
	require.ErrorContains(t, check(write(`"{\"shaping\":1,\"rules\":[{\"on\":{\"unit\":\"quic.datagram\",\"dir\":\"out\"},\"do\":[{\"duplicate\":{}}]}]}"`)), "no tls.client_hello rules")
	require.ErrorContains(t, check(write(`""`)), "missing spec")
	// A dial field sing-box's dialer refuses fails the check too.
	require.ErrorContains(t, check(write(`"{\"shaping\":1,\"rules\":[{\"on\":{\"unit\":\"tls.client_hello\",\"dir\":\"out\"},\"do\":[{\"segment\":{\"pieces\":2}}]}]}","domain_resolver":"nowhere"`)), "domain resolver not found")
	require.NoError(t, check(write(`"{\"shaping\":1,\"rules\":[{\"on\":{\"unit\":\"tls.client_hello\",\"dir\":\"out\"},\"do\":[{\"segment\":{\"pieces\":2}}]}]}"`)))
}

// check refuses a glamour inbound whose detour names no inbound, which
// sing-box itself finds only as it routes a served stream.
func TestCheckRefusesGlamourDetour(t *testing.T) {
	prev := globalCtx
	globalCtx = lbox.BaseContext()
	t.Cleanup(func() { globalCtx = prev })
	spec, err := json.Marshal(`{"shaping":1,"key":{"kdf":"raw"},"stream":{
	  "flights": [
	    {"by": "client", "fields": [
	      {"name": "r_c", "bytes": 64, "kind": "random"},
	      {"name": "tag", "bytes": 32, "kind": "tag", "prf": "hmac-sha256", "over": ["r_c", "epoch"]},
	      {"name": "garbage", "kind": "random", "bytes": {"uniform": [0, 4063]}, "until": "terminator"}]},
	    {"by": "server", "after": "tag", "fields": [
	      {"name": "r_s", "bytes": 64, "kind": "random"},
	      {"name": "garbage", "kind": "random", "bytes": {"uniform": [0, 4095]}, "until": "terminator"},
	      {"kind": "terminator"}, {"kind": "record", "empty": true}]},
	    {"by": "client", "after": "r_s", "fields": [{"kind": "terminator"}, {"kind": "record", "empty": true}]}
	  ],
	  "keys": {"kdf": "hkdf-sha256", "salt": ["r_c", "r_s"], "info": "glamour/test"},
	  "records": {"length": {"bytes": 3, "le": true, "cipher": "chacha20"}, "header": {"bytes": 1, "decoy_bit": 7},
	    "aead": "chacha20-poly1305", "max_contents": 16384},
	  "classify": {"accept_ms": 300, "deadline_ms": 50, "epoch_s": 600, "replay_per_epoch": 1024}
	}}`)
	require.NoError(t, err)
	dir := t.TempDir()
	write := func(detour string) string {
		p := filepath.Join(t.TempDir(), "config.json")
		cfg := fmt.Sprintf(`{"log":{"level":"panic"},"inbounds":[
			{"type":"glamour","tag":"g","listen":"127.0.0.1","listen_port":18333,"detour":%q,"spec":%s,
			 "key":"QkJCQkJCQkJCQkJCQkJCQkJCQkJCQkJCQkJCQkJCQkI=","state_dir":%q,
			 "masquerade":{"upstreams":["127.0.0.1:1"],"seed":"c2VlZA=="}},
			{"type":"mixed","tag":"proxy-in","listen":"127.0.0.1","listen_port":18334}]}`, detour, spec, dir)
		require.NoError(t, os.WriteFile(p, []byte(cfg), 0o600))
		return p
	}
	require.ErrorContains(t, check(write("nope")), `detour "nope": no such inbound`)
	require.NoError(t, check(write("proxy-in")))
}
