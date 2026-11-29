package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/Tencent/WeKnora/internal/envfile"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
)

func TestLoadConfigParsesExpandedYAML(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value string
		valid bool
	}{
		{"valid expansion", "127.0.0.9", true},
		{"malformed expansion", "[", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			viper.Reset()
			t.Cleanup(viper.Reset)
			previousDir := resolvedConfigDir
			t.Cleanup(func() { resolvedConfigDir = previousDir })
			t.Setenv("WEKNORA_TEST_CONFIG_HOST", tc.value)
			t.Setenv("SERVER_HOST", "")
			path := filepath.Join(t.TempDir(), "config.yaml")
			contents := "server:\n  port: 8080\n  host: ${WEKNORA_TEST_CONFIG_HOST}\n" +
				"knowledge_base:\n  chunk_size: 512\n  chunk_overlap: 80\n"
			require.NoError(t, os.WriteFile(path, []byte(contents), 0o600))
			viper.AddConfigPath(filepath.Dir(path))

			cfg, err := LoadConfig()
			if !tc.valid {
				var parseErr viper.ConfigParseError
				require.ErrorAs(t, err, &parseErr)
				require.Nil(t, cfg)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, cfg.Server)
			require.Equal(t, tc.value, cfg.Server.Host)
		})
	}
}

func TestRepoConfigYamlDefaultsLoopbackWithEnvAndEnvfileOverrides(t *testing.T) {
	repoConfigDir, err := filepath.Abs(filepath.Join("..", "..", "config"))
	require.NoError(t, err)

	loadRepoConfig := func(t *testing.T) *Config {
		t.Helper()
		viper.Reset()
		t.Cleanup(viper.Reset)
		previousDir := resolvedConfigDir
		t.Cleanup(func() { resolvedConfigDir = previousDir })
		viper.AddConfigPath(repoConfigDir)
		cfg, err := LoadConfig()
		require.NoError(t, err)
		require.NotNil(t, cfg.Server)
		return cfg
	}

	t.Run("default_config_yaml_binds_loopback", func(t *testing.T) {
		t.Setenv("SERVER_HOST", "")
		t.Setenv("SERVER_PORT", "")
		// Note: viper treats empty env var as unset ONLY when truly unset.
		require.NoError(t, os.Unsetenv("SERVER_HOST"))
		require.NoError(t, os.Unsetenv("SERVER_PORT"))
		cfg := loadRepoConfig(t)
		require.Equal(t, "127.0.0.1", cfg.Server.Host)
		require.Equal(t, 8080, cfg.Server.Port)
	})

	t.Run("explicit_env_overrides_loopback_default", func(t *testing.T) {
		t.Setenv("SERVER_HOST", "0.0.0.0")
		t.Setenv("SERVER_PORT", "18080")
		cfg := loadRepoConfig(t)
		require.Equal(t, "0.0.0.0", cfg.Server.Host)
		require.Equal(t, 18080, cfg.Server.Port)
	})

	t.Run("lite_envfile_and_process_env_precedence_preserved", func(t *testing.T) {
		tmp := t.TempDir()
		require.NoError(t, os.WriteFile(
			filepath.Join(tmp, ".env.lite"),
			[]byte("SERVER_HOST=127.0.0.2\nSERVER_PORT=19090\n"),
			0o600,
		))
		t.Chdir(tmp)
		t.Setenv("ENV_FILE", "")
		t.Setenv("SERVER_HOST", "")
		t.Setenv("SERVER_PORT", "")
		require.NoError(t, os.Unsetenv("ENV_FILE"))
		require.NoError(t, os.Unsetenv("SERVER_HOST"))
		require.NoError(t, os.Unsetenv("SERVER_PORT"))

		require.NoError(t, envfile.Load(true))
		cfg := loadRepoConfig(t)
		require.Equal(t, "127.0.0.2", cfg.Server.Host)
		require.Equal(t, 19090, cfg.Server.Port)

		// Process environment still takes precedence over .env.lite and config.yaml.
		t.Setenv("SERVER_HOST", "0.0.0.0")
		cfgOverride := loadRepoConfig(t)
		require.Equal(t, "0.0.0.0", cfgOverride.Server.Host)
	})
}
