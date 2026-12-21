//go:build unix && with_quic

package main

import (
	"bufio"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Loopback closes the socket it listens on, so repeated calls in one
// process don't leak them.
func TestLoopbackClosesItsSockets(t *testing.T) {
	openFDs := func() int {
		n := 0
		var st syscall.Stat_t
		for fd := range 4096 {
			if syscall.Fstat(fd, &st) == nil {
				n++
			}
		}
		return n
	}
	requireDone(t, Loopback(job([]byte(emptySpec))), false)
	// A leaked socket is closed only by its finalizer, so the collector
	// stays off while the sockets are counted.
	defer debug.SetGCPercent(debug.SetGCPercent(-1))
	before := openFDs()
	for range 10 {
		requireDone(t, Loopback(job([]byte(emptySpec))), false)
	}
	require.LessOrEqual(t, openFDs(), before+3, "ten loopbacks left sockets open")
}

// A server whose arrival log fails, and whose stdout then can't take the
// arrivals-error line, stops with exit 3, rather than serve on with the
// coordinator never told the batch is void.
func TestServerExits3WhenItCantReportLostArrivals(t *testing.T) {
	dir := t.TempDir()
	spec := filepath.Join(dir, "spec.json")
	require.NoError(t, os.WriteFile(spec, []byte(emptySpec), 0o600))
	// The arrival log is a pipe nobody reads, so its first line fails.
	ar, aw, err := os.Pipe()
	require.NoError(t, err)
	ar.Close()
	defer aw.Close()
	port := freeUDPPort(t)
	cmd := exec.Command(os.Args[0], "server", "--spec", spec, "--listen", "127.0.0.1:"+port, "--sni", sni,
		"--cert", filepath.Join(dir, "c.pem"), "--cert-key", filepath.Join(dir, "k.pem"), "--arrivals", "/dev/fd/3")
	cmd.Env = append(os.Environ(), "GLAMOUR_EVAL_CHILD=1")
	cmd.ExtraFiles = []*os.File{aw}
	out, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	defer cmd.Process.Kill()
	line, err := bufio.NewReader(out).ReadString('\n')
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(line, "ready "), line)
	out.Close()
	c, err := net.Dial("udp", "127.0.0.1:"+port)
	require.NoError(t, err)
	defer c.Close()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	deadline := time.Now().Add(20 * time.Second)
	for {
		c.Write([]byte("a datagram"))
		select {
		case err := <-done:
			var ee *exec.ExitError
			require.ErrorAs(t, err, &ee)
			require.Equal(t, 3, ee.ExitCode(), "%v", err)
			return
		case <-time.After(100 * time.Millisecond):
		}
		require.True(t, time.Now().Before(deadline), "the server kept serving")
	}
}

// A closed stdout can't take the results: the command exits 3, not by
// SIGPIPE.
func TestClosedStdoutExits3(t *testing.T) {
	dir := t.TempDir()
	spec := filepath.Join(dir, "spec.json")
	require.NoError(t, os.WriteFile(spec, builtin(t, "initial-decoy"), 0o600))
	cert := filepath.Join(dir, "c.pem")
	certPEM, _, err := selfSigned(sni)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(cert, certPEM, 0o600))
	r, w, err := os.Pipe()
	require.NoError(t, err)
	r.Close()
	cmd := exec.Command(os.Args[0], "client", "--spec", spec, "--server", "127.0.0.1:9", "--sni", sni, "--cert", cert)
	cmd.Env = append(os.Environ(), "GLAMOUR_EVAL_CHILD=1")
	cmd.Stdout = w
	err = cmd.Run()
	w.Close()
	var ee *exec.ExitError
	require.ErrorAs(t, err, &ee)
	require.Equal(t, 3, ee.ExitCode(), "%v", err)
}
