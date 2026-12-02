package detection

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"testing"
)

func TestHTTPContextUsesActualListenerAndTLS(t *testing.T) {
	req, _ := http.NewRequest("GET", "https://virtual.example/", nil)
	req.RemoteAddr = "[2001:db8::10]:1234"
	req.TLS = &tls.ConnectionState{}
	local := &net.TCPAddr{IP: net.ParseIP("2001:db8::20"), Port: 8443}
	req = req.WithContext(context.WithValue(req.Context(), http.LocalAddrContextKey, local))
	dc, err := MakeContextWithRequest(req)
	if err != nil {
		t.Fatal(err)
	}
	if dc.Scheme != "https" || dc.RemoteAddr != "2001:db8::10" || dc.RemotePort != 1234 || dc.LocalAddr != "2001:db8::20" || dc.LocalPort != 8443 {
		t.Fatalf("wrong connection metadata: %+v", dc)
	}
}
