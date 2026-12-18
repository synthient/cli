package auth

import (
	"bufio"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/synthient/cli/internal/conf"
	"github.com/synthient/synthient-go"
	"github.com/zalando/go-keyring"
)

var ErrNoCredentials = errors.New("no synthient api key found")

type Credentials struct {
	Key    string
	Source string
}

// httpClient returns the process-wide HTTP client shared by every Synthient
// client, so concurrent requests (parallel MCP tool calls, batch lookups)
// reuse pooled TCP+TLS connections instead of churning them. It sets no
// Client.Timeout so long streams and downloads are never cut off; slow servers
// are bounded by ResponseHeaderTimeout and request contexts instead.
var httpClient = sync.OnceValue(func() *http.Client {
	var transport *http.Transport
	if t, ok := http.DefaultTransport.(*http.Transport); ok {
		transport = t.Clone()
	} else {
		transport = &http.Transport{Proxy: http.ProxyFromEnvironment}
	}
	transport.ResponseHeaderTimeout = time.Minute
	transport.MaxIdleConns = 64
	transport.MaxIdleConnsPerHost = 32
	transport.IdleConnTimeout = 90 * time.Second
	transport.ForceAttemptHTTP2 = true
	transport.ReadBufferSize = 64 << 10
	transport.WriteBufferSize = 64 << 10
	return &http.Client{Transport: transport}
})

// SynthientClient reads the API key and returns a client for it.
func SynthientClient(config conf.Config) (*synthient.Client, error) {
	credentials, err := ReadCredentials()
	if err != nil {
		return nil, err
	}
	return SynthientClientWithCredentials(config, credentials)
}

// SynthientClientWithCredentials returns a client for already-read
// credentials, avoiding a second env/.env/keychain lookup.
func SynthientClientWithCredentials(config conf.Config, credentials Credentials) (*synthient.Client, error) {
	return SynthientClientWithKey(config, credentials.Key)
}

// SynthientClientWithKey returns a client for key using the shared, tuned
// HTTP transport.
func SynthientClientWithKey(config conf.Config, key string) (*synthient.Client, error) {
	opts := append([]synthient.Option{synthient.WithHTTPClient(httpClient())}, config.ClientOptions()...)
	return synthient.NewClient(key, opts...)
}

func ReadCredentials() (Credentials, error) {
	key := strings.TrimSpace(os.Getenv("SYNTHIENT_API_KEY"))
	if key != "" {
		return Credentials{Key: key, Source: "env"}, nil
	}

	key = readDotEnvKey()
	if key != "" {
		return Credentials{Key: key, Source: ".env"}, nil
	}

	keyringKey, err := ReadKeyring()
	if err != nil {
		if errors.Is(err, keyring.ErrNotFound) {
			return Credentials{}, ErrNoCredentials
		}
		return Credentials{}, fmt.Errorf("getting api key from keyring: %w", err)
	}
	return Credentials{Key: keyringKey, Source: "keychain"}, nil
}

func ReadCredentialsStatus() Credentials {
	key := strings.TrimSpace(os.Getenv("SYNTHIENT_API_KEY"))
	if key != "" {
		return Credentials{Key: key, Source: "env"}
	}

	key = readDotEnvKey()
	if key != "" {
		return Credentials{Key: key, Source: ".env"}
	}

	keyringKey, err := ReadKeyring()
	if err == nil && keyringKey != "" {
		return Credentials{Key: keyringKey, Source: "keychain"}
	}
	return Credentials{Source: "missing"}
}

func readDotEnvKey() string {
	file, err := os.Open(".env")
	if err != nil {
		return ""
	}
	defer func() { _ = file.Close() }()

	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok || strings.TrimSpace(key) != "SYNTHIENT_API_KEY" {
			continue
		}
		return strings.Trim(strings.TrimSpace(value), `"'`)
	}
	return ""
}
