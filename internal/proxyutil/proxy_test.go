package proxyutil

import (
	"context"
	"errors"
	"io"
	"net"
	"testing"
	"time"
)

func TestSOCKSTransportDialContextHonorsCancellation(t *testing.T) {
	listener, errListen := net.Listen("tcp", "127.0.0.1:0")
	if errListen != nil {
		t.Fatalf("Listen() error = %v", errListen)
	}
	defer func() {
		if errClose := listener.Close(); errClose != nil && !errors.Is(errClose, net.ErrClosed) {
			t.Errorf("listener close error = %v", errClose)
		}
	}()

	accepted := make(chan net.Conn, 1)
	go func() {
		conn, errAccept := listener.Accept()
		if errAccept == nil {
			accepted <- conn
		}
	}()

	transport, _, errTransport := BuildHTTPTransport("socks5://" + listener.Addr().String())
	if errTransport != nil {
		t.Fatalf("BuildHTTPTransport() error = %v", errTransport)
	}
	dialCtx, cancelDial := context.WithCancel(context.Background())
	defer cancelDial()
	dialResult := make(chan error, 1)
	go func() {
		conn, errDial := transport.DialContext(dialCtx, "tcp", "example.com:443")
		if conn != nil {
			_ = conn.Close()
		}
		dialResult <- errDial
	}()

	var conn net.Conn
	select {
	case conn = <-accepted:
	case <-time.After(5 * time.Second):
		t.Fatal("SOCKS proxy did not accept the test connection")
	}
	defer func() {
		if errClose := conn.Close(); errClose != nil && !errors.Is(errClose, net.ErrClosed) {
			t.Errorf("proxy connection close error = %v", errClose)
		}
	}()
	if errDeadline := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); errDeadline != nil {
		t.Fatalf("SetReadDeadline() error = %v", errDeadline)
	}
	// Observe the SOCKS greeting before cancellation, then leave the handshake
	// unanswered so only the context can interrupt the client's blocked read.
	if _, errRead := io.ReadFull(conn, make([]byte, 3)); errRead != nil {
		t.Fatalf("read SOCKS greeting error = %v", errRead)
	}
	cancelDial()
	select {
	case errDial := <-dialResult:
		if errDial == nil || !errors.Is(dialCtx.Err(), context.Canceled) {
			t.Fatalf("DialContext() error/context = %v/%v, want context cancellation", errDial, dialCtx.Err())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("SOCKS dial did not return after context cancellation")
	}
}

func TestNormalizeURL(t *testing.T) {
	for _, tc := range []struct {
		name, raw, want string
	}{
		{"root", " socks5://host:1080/ ", "socks5://host:1080"},
		{"escaped userinfo", "socks5h://u:p%2F%40%23@[::1]:1080/", "socks5h://u:p%2F%40%23@[::1]:1080"},
		{"http", "http://host:8080/", "http://host:8080/"},
		{"https", "https://host:443/", "https://host:443/"},
		{"double slash", "socks5://host:1080//", "socks5://host:1080//"},
		{"path", "socks5://host:1080/path/", "socks5://host:1080/path/"},
		{"query", "socks5://host:1080/?q=/", "socks5://host:1080/?q=/"},
		{"fragment", "socks5://host:1080/#/", "socks5://host:1080/#/"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if NormalizeURL(tc.raw) != tc.want || NormalizeURL(tc.want) != tc.want {
				t.Fatal("unexpected proxy URL normalization")
			}
		})
	}
}

func TestValidSOCKS5(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
		ok   bool
	}{
		{"username and escaped password", "socks5://name:p%40ss@127.0.0.1:1080", true},
		{"remote resolution", "socks5h://host.example:1080", true},
		{"root", "socks5://host.example:1080/", true},
		{"remote root", "socks5h://[::1]:1080/", true},
		{"root without port", "socks5://host/", false},
		{"double slash", "socks5://host:8080//", false},
		{"encoded slash", "socks5://host:8080/%2F", false},
		{"root with query", "socks5://host:8080/?", false},
		{"root with fragment", "socks5://host:8080/#", false},
		{"ipv6", "socks5://[2001:db8::1]:65535", true},
		{"missing scheme", "localhost:1080", false},
		{"direct", "direct", false},
		{"global", "", false},
		{"wrong scheme", "https://localhost:1080", false},
		{"user only", "socks5://name@host:8080", false},
		{"no host", "socks5://:1080", false},
		{"missing port", "socks5://host", false},
		{"large port", "socks5://host:65536", false},
		{"zero port", "socks5://host:0", false},
		{"unbracketed ipv6", "socks5://::1:1080", false},
		{"query", "socks5://host:8080?secret", false},
		{"fragment", "socks5://host:8080#secret", false},
		{"path", "socks5://host:8080/path", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if ValidSOCKS5(tc.raw) != tc.ok {
				t.Fatalf("validity should be %v", tc.ok)
			}
		})
	}
}
