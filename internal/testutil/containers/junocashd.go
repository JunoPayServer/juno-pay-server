package containers

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/client"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
)

const (
	defaultJunocashVersion = "0.9.13"
	defaultRPCUser         = "rpcuser"
	defaultRPCPassword     = "rpcpass"
	nu62BranchID           = "5437f330"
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

	cmd := []string{
		"-server=1",
		"-txindex=1",
		"-daemon=0",
		"-printtoconsole=1",
		"-datadir=/data",
		"-rpcbind=0.0.0.0",
		"-rpcallowip=0.0.0.0/0",
		"-rpcport=8232",
		"-rpcuser=" + rpcUser,
		"-rpcpassword=" + rpcPass,
	}
	// Opt-in regtest NU6.2 activation (consensus branch id 5437f330) at a given height.
	if h := strings.TrimSpace(os.Getenv("JUNO_TEST_NU62_HEIGHT")); h != "" {
		if n, err := strconv.ParseUint(h, 10, 32); err != nil || n == 0 {
			return nil, fmt.Errorf("invalid JUNO_TEST_NU62_HEIGHT %q", h)
		}
		cmd = append(cmd, "-nuparams="+nu62BranchID+":"+h)
	}

	req := testcontainers.ContainerRequest{
		Name:          testContainerName("junopay-test-junocashd"),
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
		Env: map[string]string{
			"JUNO_CHAIN":    "regtest",
			"JUNO_DATADIR":  "/data",
			"JUNO_RPC_USER": rpcUser,
			"JUNO_RPC_PASS": rpcPass,
			"JUNO_RPC_PORT": "8232",
		},
		Labels: map[string]string{
			"com.junopayserver.test.role": "junocashd-regtest",
		},
		ExposedPorts: []string{"8232/tcp"},
		Cmd:          cmd,
		WaitingFor:   wait.ForListeningPort("8232/tcp").WithStartupTimeout(90 * time.Second),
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

	j := &Junocashd{
		ContainerID: c.GetContainerID(),
		RPCUser:     rpcUser,
		RPCPassword: rpcPass,
		c:           c,
	}
	j.RPCURL = containerRPCURL(host, rpcPort.Port())

	if err := waitForRPCReady(ctx, j); err != nil {
		_ = c.Terminate(ctx)
		return nil, err
	}

	return j, nil
}

func (j *Junocashd) Terminate(ctx context.Context) error {
	if j == nil || j.c == nil {
		return nil
	}
	return j.c.Terminate(ctx)
}

func (j *Junocashd) Restart(ctx context.Context) error {
	if j == nil || j.c == nil {
		return fmt.Errorf("junocashd container not started")
	}

	timeout := 30 * time.Second
	if err := j.c.Stop(ctx, &timeout); err != nil {
		return fmt.Errorf("stop junocashd: %w", err)
	}
	if err := j.c.Start(ctx); err != nil {
		return fmt.Errorf("start junocashd: %w", err)
	}

	host, err := j.c.Host(ctx)
	if err != nil {
		return fmt.Errorf("junocashd host: %w", err)
	}
	rpcPort, err := j.c.MappedPort(ctx, "8232/tcp")
	if err != nil {
		return fmt.Errorf("junocashd RPC port: %w", err)
	}
	j.RPCURL = containerRPCURL(host, rpcPort.Port())
	if err := waitForRPCReady(ctx, j); err != nil {
		return fmt.Errorf("wait for junocashd RPC: %w", err)
	}

	return nil
}

func (j *Junocashd) CLI(ctx context.Context, args ...string) ([]byte, []byte, error) {
	if j == nil || j.c == nil {
		return nil, nil, fmt.Errorf("junocashd container not started")
	}

	cmd := append([]string{
		"junocash-cli",
		"-regtest",
		"-datadir=/data",
		"-rpcuser=" + j.RPCUser,
		"-rpcpassword=" + j.RPCPassword,
		"-rpcport=8232",
	}, args...)

	exitCode, reader, err := j.c.Exec(ctx, cmd)
	if err != nil {
		return nil, nil, err
	}
	raw, err := io.ReadAll(reader)
	if err != nil {
		return nil, nil, err
	}

	var stdout, stderr bytes.Buffer
	if _, err := stdcopy.StdCopy(&stdout, &stderr, bytes.NewReader(raw)); err != nil {
		stdout.Write(raw)
	}
	if exitCode != 0 {
		return stdout.Bytes(), stderr.Bytes(), fmt.Errorf("junocash-cli exit %d", exitCode)
	}
	return stdout.Bytes(), stderr.Bytes(), nil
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

func waitForRPCReady(ctx context.Context, jd *Junocashd) error {
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()

	for {
		_, _, err := jd.CLI(ctx, "getblockcount")
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}
