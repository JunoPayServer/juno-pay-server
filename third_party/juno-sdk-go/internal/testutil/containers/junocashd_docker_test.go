//go:build docker

package containers

import (
	"strings"
	"testing"
)

func TestContainerRPCURL(t *testing.T) {
	tests := []struct {
		name string
		host string
		port string
		want string
	}{
		{name: "docker desktop loopback", host: "localhost", port: "18232", want: "http://127.0.0.1:18232"},
		{name: "remote IPv4", host: "192.0.2.10", port: "18232", want: "http://192.0.2.10:18232"},
		{name: "remote IPv6", host: "2001:db8::10", port: "18232", want: "http://[2001:db8::10]:18232"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := containerRPCURL(tt.host, tt.port); got != tt.want {
				t.Fatalf("containerRPCURL(%q, %q) = %q, want %q", tt.host, tt.port, got, tt.want)
			}
		})
	}
}

func TestTestContainerName(t *testing.T) {
	const prefix = "juno-sdk-test-junocashd"
	name := testContainerName(prefix)
	if !strings.HasPrefix(name, prefix+"-") {
		t.Fatalf("testContainerName() = %q, want prefix %q", name, prefix+"-")
	}
}
