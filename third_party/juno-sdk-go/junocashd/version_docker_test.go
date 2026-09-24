//go:build docker && (integration || e2e)

package junocashd_test

import (
	"context"
	"testing"
	"time"

	"github.com/JunoPayServer/juno-sdk-go/internal/testutil"
	"github.com/JunoPayServer/juno-sdk-go/junocashd"
)

func TestDockerJunocashdVersion(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	r, err := testutil.StartJunocashd(ctx, testutil.JunocashdConfig{})
	if err != nil {
		t.Fatalf("StartJunocashd: %v", err)
	}
	defer func() { _ = r.Stop(context.Background()) }()

	client := junocashd.New(r.RPCURL, r.RPCUser, r.RPCPassword)
	var networkInfo struct {
		Subversion string `json:"subversion"`
	}
	if err := client.Call(ctx, "getnetworkinfo", nil, &networkInfo); err != nil {
		t.Fatalf("getnetworkinfo: %v", err)
	}
	if networkInfo.Subversion != "/Junocash:0.9.13/" {
		t.Fatalf("subversion=%q want %q", networkInfo.Subversion, "/Junocash:0.9.13/")
	}
}
