package upnp

import (
	"net"
	"testing"
)

func TestIsPublicExternalIP(t *testing.T) {
	tests := []struct {
		name string
		ip   string
		want bool
	}{
		{name: "public IPv4", ip: "124.127.150.207", want: true},
		{name: "unspecified", ip: "0.0.0.0", want: false},
		{name: "RFC1918", ip: "192.168.1.1", want: false},
		{name: "carrier grade NAT lower bound", ip: "100.64.0.0", want: false},
		{name: "carrier grade NAT", ip: "100.84.0.1", want: false},
		{name: "carrier grade NAT upper bound", ip: "100.127.255.255", want: false},
		{name: "outside carrier grade NAT", ip: "100.128.0.1", want: true},
		{name: "loopback", ip: "127.0.0.1", want: false},
		{name: "IPv6 is not an IGDv1 IPv4 endpoint", ip: "2001:4860:4860::8888", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsPublicExternalIP(net.ParseIP(tt.ip)); got != tt.want {
				t.Fatalf("IsPublicExternalIP(%s) = %v, want %v", tt.ip, got, tt.want)
			}
		})
	}
}
