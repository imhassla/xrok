package cmd

import (
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"xrok/cmd/p2p"
)

func TestSOCKS5ConnectDomainAndCloseIdempotent(t *testing.T) {
	up, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Skipf("loopback sockets unavailable in this environment: %v", err)
	}
	defer up.Close()
	go func() {
		c, e := up.Accept()
		if e == nil {
			defer c.Close()
			io.Copy(c, c)
		}
	}()
	s, err := NewSOCKS5Server("127.0.0.1:0", func(target string) (net.Conn, error) { return net.Dial("tcp", target) })
	if err != nil {
		t.Skipf("loopback sockets unavailable in this environment: %v", err)
	}
	go s.Serve()
	defer s.Close()
	defer s.Close()
	c, err := net.Dial("tcp", s.listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err = c.Write([]byte{5, 1, 0}); err != nil {
		t.Fatal(err)
	}
	resp := make([]byte, 2)
	if _, err = io.ReadFull(c, resp); err != nil {
		t.Fatal(err)
	}
	if resp[0] != 5 || resp[1] != 0 {
		t.Fatalf("auth=%v", resp)
	}
	host, port, _ := net.SplitHostPort(up.Addr().String())
	ip := net.ParseIP(host).To4()
	request := []byte{5, 1, 0, 1}
	request = append(request, ip...)
	p := make([]byte, 2)
	binary.BigEndian.PutUint16(p, uint16(mustPort(t, port)))
	request = append(request, p...)
	if _, err = c.Write(request); err != nil {
		t.Fatal(err)
	}
	reply := make([]byte, 10)
	if _, err = io.ReadFull(c, reply); err != nil {
		t.Fatal(err)
	}
	if reply[1] != 0 {
		t.Fatalf("reply=%v", reply)
	}
	if _, err = c.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, 5)
	if _, err = io.ReadFull(c, got); err != nil {
		t.Fatal(err)
	}
	if string(got) != "hello" {
		t.Fatalf("got %q", got)
	}
}

func mustPort(t *testing.T, s string) int {
	t.Helper()
	var p int
	if _, err := fmt.Sscan(s, &p); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestTunnelFlag(t *testing.T) {
	var tunnels tunnelFlag
	for _, value := range []string{"web:127.0.0.1:8080", "127.0.0.1:9000"} {
		if err := tunnels.Set(value); err != nil {
			t.Fatal(err)
		}
	}
	if tunnels[0].Name != "web" || tunnels[0].Target != "127.0.0.1:8080" {
		t.Fatalf("unexpected named tunnel: %+v", tunnels[0])
	}
}

func TestUDPAndReverseFlags(t *testing.T) {
	var udp udpFlag
	if err := udp.Set(":5353:127.0.0.1:53"); err != nil {
		t.Fatal(err)
	}
	if udp[0].LocalAddr != ":5353" || udp[0].RemoteAddr != "127.0.0.1:53" {
		t.Fatalf("unexpected UDP config: %+v", udp[0])
	}
	var reverse reverseFlag
	if err := reverse.Set("2222:127.0.0.1:22"); err != nil {
		t.Fatal(err)
	}
	if reverse[0].Remote != ":2222" || reverse[0].Local != "127.0.0.1:22" {
		t.Fatalf("unexpected reverse config: %+v", reverse[0])
	}
}

func TestHeaderFlagRejectsInjection(t *testing.T) {
	headers := headerFlag{}
	if err := headers.Set("X-Test: value"); err != nil {
		t.Fatal(err)
	}
	if headers["X-Test"] != "value" {
		t.Fatalf("unexpected headers: %#v", headers)
	}
	if err := headers.Set("X-Test: ok\r\nInjected: true"); err == nil {
		t.Fatal("expected CRLF injection to be rejected")
	}
}

func TestReconnectBackoffBounds(t *testing.T) {
	cfg := ReconnectConfig{InitialWait: time.Second, MaxWait: 4 * time.Second, Multiplier: 2}
	if got := cfg.Backoff(0); got != time.Second {
		t.Fatalf("initial backoff = %s", got)
	}
	if got := cfg.Backoff(10); got < 4*time.Second || got > 5*time.Second {
		t.Fatalf("capped jittered backoff out of range: %s", got)
	}
}

func TestP2PWithoutIDAdoptsServerAssignedIdentity(t *testing.T) {
	manager := p2p.NewP2PManager("", "")
	state := &clientState{}
	activateP2PManager(state, manager, manager.SignalingPeerInfo())

	adoptAssignedP2PIdentity(state, "alice")
	if state.P2PInfo.PeerID != "alice" || manager.SignalingPeerInfo().PeerID != "alice" {
		t.Fatalf("assigned identity not adopted: info=%q manager=%q", state.P2PInfo.PeerID, manager.SignalingPeerInfo().PeerID)
	}
	adoptAssignedP2PIdentity(state, "mallory")
	if state.P2PInfo.PeerID != "alice" || manager.SignalingPeerInfo().PeerID != "alice" {
		t.Fatal("an established P2P identity was replaced")
	}
}

func TestFetchViaP2PLooksUpOwnerOnRegistrationPort(t *testing.T) {
	var lookups atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/p2p/tunnel-owner" && r.URL.Query().Get("tunnel") == "app" {
			lookups.Add(1)
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	addr := srv.Listener.Addr().(*net.TCPAddr)
	state := &clientState{
		P2PEnabled: true, ServerAddr: "127.0.0.1", ServerPort: addr.Port,
		TLSConfig: srv.Client().Transport.(*http.Transport).TLSClientConfig,
	}
	req := httptest.NewRequest(http.MethodGet, "https://app.example.com/", nil)
	for i := 0; i < 2; i++ {
		if _, used, err := FetchViaP2P(state, "https://app.example.com/", req); used || err != nil {
			t.Fatalf("unexpected P2P result: used=%v err=%v", used, err)
		}
	}
	if lookups.Load() != 2 {
		t.Fatalf("owner lookups on registration port = %d, want 2", lookups.Load())
	}
	if first := state.p2pOwnerLookupClient(); first != state.p2pOwnerLookupClient() {
		t.Fatal("owner lookup client is not reused")
	}
}

func TestP2POwnerLookupRejectsRedirect(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/lookup" {
			t.Error("owner lookup followed a redirect")
			return
		}
		http.Redirect(w, r, "/other", http.StatusFound)
	}))
	defer srv.Close()
	state := &clientState{TLSConfig: srv.Client().Transport.(*http.Transport).TLSClientConfig}
	req, err := http.NewRequest(http.MethodGet, srv.URL+"/lookup", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-API-Token", "test-only")
	resp, err := state.p2pOwnerLookupClient().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("unexpected response: %s", resp.Status)
	}
}
