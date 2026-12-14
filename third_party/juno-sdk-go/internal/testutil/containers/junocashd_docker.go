//go:build docker

package containers

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/moby/moby/client"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
)

const (
	defaultJunocashVersion = "0.9.13"
	defaultRPCUser         = "rpcuser"
	defaultRPCPassword     = "rpcpass"
)

type Junocashd struct {
	ContainerID string
	RPCURL      string
	RPCUser     string
	RPCPassword string

	c testcontainers.Container
}

func StartJunocashd(ctx context.Context) (*Junocashd, error) {
	version := defaultJunocashVersion
	rpcUser := defaultRPCUser
	rpcPass := defaultRPCPassword

	req := testcontainers.ContainerRequest{
		Name:          testContainerName("juno-sdk-test-junocashd"),
		ImagePlatform: "linux/amd64",
		FromDockerfile: testcontainers.FromDockerfile{
			Context:    repoRoot(),
			Dockerfile: "docker/junocashd/Dockerfile",
			BuildArgs: map[string]*string{
				"JUNOCASH_VERSION": &version,
			},
			BuildOptionsModifier: func(opts *client.ImageBuildOptions) {
				// Requesting BuildKit over the raw build API needs a client session
				// that testcontainers does not open, so the daemon rejects the
				// request. The classic builder handles this Dockerfile fine.
				opts.Platforms = []ocispec.Platform{{OS: "linux", Architecture: "amd64"}}
			},
		},
		Labels: map[string]string{
			"com.junopayserver.test.role": "junocashd-regtest",
		},
		ExposedPorts: []string{"8232/tcp"},
		Cmd: []string{
			"-regtest",
			"-server=1",
			"-txindex=1",
			"-daemon=0",
			"-listen=0",
			"-printtoconsole=1",
			"-datadir=/data",
			"-rpcbind=0.0.0.0",
			"-rpcallowip=0.0.0.0/0",
			"-rpcport=8232",
			"-rpcuser=" + rpcUser,
			"-rpcpassword=" + rpcPass,
		},
		WaitingFor: wait.ForListeningPort("8232/tcp").WithStartupTimeout(60 * time.Second),
	}
	if os.Getenv("JUNO_TEST_LOG") != "" {
		req.FromDockerfile.BuildLogWriter = os.Stdout
		req.LogConsumerCfg = &testcontainers.LogConsumerConfig{
			Consumers: []testcontainers.LogConsumer{&testcontainers.StdoutLogConsumer{}},
		}
	}

	c, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: req,
		Started:          true,
	})
	if err != nil {
		return nil, err
	}

	host, err := c.Host(ctx)
	if err != nil {
		_ = c.Terminate(ctx)
		return nil, err
	}

	rpcPort, err := c.MappedPort(ctx, "8232/tcp")
	if err != nil {
		_ = c.Terminate(ctx)
		return nil, err
	}

	return &Junocashd{
		ContainerID: c.GetContainerID(),
		RPCURL:      containerRPCURL(host, rpcPort.Port()),
		RPCUser:     rpcUser,
		RPCPassword: rpcPass,
		c:           c,
	}, nil
}

func (j *Junocashd) Terminate(ctx context.Context) error {
	if j == nil || j.c == nil {
		return nil
	}
	return j.c.Terminate(ctx)
}

func repoRoot() string {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		return "."
	}
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", "..", ".."))
}

func containerRPCURL(host, port string) string {
	if host == "localhost" {
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(host, port)
}

func testContainerName(prefix string) string {
	return fmt.Sprintf("%s-%d-%d", prefix, os.Getpid(), time.Now().UnixNano())
}
