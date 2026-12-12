package executor

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestMain points CODEX_HOME at an empty directory so the developer's real
// ~/.codex/config.toml never leaks into the codex argument lists tests assert on.
// tests that need a codex home set their own with t.Setenv.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "loopai-codex-home-")
	if err != nil {
		panic(err)
	}
	if err := os.Setenv("CODEX_HOME", dir); err != nil {
		panic(err)
	}
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

func TestStreamIdleTimeoutOverride(t *testing.T) {
	const customProvider = "model_provider = \"cliproxy\"\nmodel = \"gpt\"\n\n[model_providers.cliproxy]\nname = \"CLIProxyAPI\"\n"

	tests := []struct {
		name      string
		config    string // "" = no config.toml
		extraArgs string
		want      []string
	}{
		{name: "no config file", want: nil},
		{name: "custom provider defined", config: customProvider,
			want: []string{"-c", "model_providers.cliproxy.stream_idle_timeout_ms=1234"}},
		{name: "built-in provider has no table", config: "model_provider = \"openai\"\n", want: nil},
		{name: "no model_provider key", config: "model = \"gpt\"\n[model_providers.cliproxy]\n", want: nil},
		{name: "provider named in a table only is not top-level",
			config: "[profiles.x]\nmodel_provider = \"cliproxy\"\n[model_providers.cliproxy]\n", want: nil},
		{name: "quoted table header and trailing comment",
			config: "model_provider = 'my-proxy' # proxy\n[ model_providers.\"my-proxy\" ]\n",
			want:   []string{"-c", "model_providers.my-proxy.stream_idle_timeout_ms=1234"}},
		{name: "extras choose another defined provider",
			config:    customProvider + "[model_providers.other]\n",
			extraArgs: `-c model_provider="other"`,
			want:      []string{"-c", "model_providers.other.stream_idle_timeout_ms=1234"}},
		{name: "extras choose a built-in provider", config: customProvider,
			extraArgs: "--config=model_provider=openai", want: nil},
		{name: "unsafe provider id", config: "model_provider = \"a.b\"\n[model_providers.\"a.b\"]\n", want: nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("CODEX_HOME", home)
			if tt.config != "" {
				require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(tt.config), 0o600))
			}
			assert.Equal(t, tt.want, streamIdleTimeoutOverride(tt.extraArgs, 1234))
		})
	}
}

func TestCodexExecutor_Run_StreamIdleTimeoutForCustomProvider(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"),
		[]byte("model_provider = \"cliproxy\"\n[model_providers.cliproxy]\n"), 0o600))

	var capturedArgs []string
	mock := &mockCodexRunner{
		runFunc: func(_ context.Context, _ string, args ...string) (CodexStreams, func() error, error) {
			capturedArgs = args
			return mockStreams("", "result"), mockWait(), nil
		},
	}
	e := &CodexExecutor{runner: mock}

	result := e.Run(context.Background(), "test prompt")

	require.NoError(t, result.Error)
	assert.Contains(t, capturedArgs, "model_providers.cliproxy.stream_idle_timeout_ms=3600000")
	assert.NotContains(t, capturedArgs, "stream_idle_timeout_ms=3600000")
}
