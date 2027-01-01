package main

import (
	"os"

	"github.com/henvic/vendorseal/internal/ai"
	"github.com/henvic/vendorseal/internal/review"
)

// processEnv captures all environment variables and standard OS directories
// once at CLI startup so subcommands and internal packages receive explicit
// configuration rather than reading global process state directly.
type processEnv struct {
	review    review.Env
	ai        ai.Env
	govulnDB  string
	configDir string
	cacheDir  string
}

// diffToolchainKeys are forwarded to isolated git diff --no-index subprocesses
// for relocated Git installations.
var diffToolchainKeys = [...]string{
	"DEVELOPER_DIR",
	"LD_LIBRARY_PATH",
	"DYLD_LIBRARY_PATH",
	"DYLD_FALLBACK_LIBRARY_PATH",
}

// readProcessEnv snapshots the process environment variables and OS directories
// consumed by Vendorseal.
func readProcessEnv() processEnv {
	configDir, _ := os.UserConfigDir()
	cacheDir, _ := os.UserCacheDir()
	homeDir, _ := os.UserHomeDir()
	return lookupProcessEnv(os.LookupEnv, configDir, cacheDir, homeDir, os.TempDir())
}

// lookupProcessEnv builds a processEnv from lookup and standard OS directories.
func lookupProcessEnv(lookup func(string) (string, bool), configDir, cacheDir, homeDir, tempDir string) processEnv {
	get := func(key string) string {
		v, _ := lookup(key)
		return v
	}
	pathEnv := get("PATH")
	var toolchainEnv []string
	for _, key := range diffToolchainKeys {
		if value, ok := lookup(key); ok {
			toolchainEnv = append(toolchainEnv, key+"="+value)
		}
	}
	return processEnv{
		review: review.Env{
			Path:             pathEnv,
			DisableWorkspace: get("GOWORK") == "off",
			GitExecPath:      get("GIT_EXEC_PATH"),
			ToolchainEnv:     toolchainEnv,
		},
		ai: ai.Env{
			Path:                     pathEnv,
			LocalURL:                 get("VENDORSEAL_LOCAL_URL"),
			LocalAPIKey:              get("VENDORSEAL_LOCAL_API_KEY"),
			OpenAIAPIKey:             get("OPENAI_API_KEY"),
			CodexAPIKey:              get("CODEX_API_KEY"),
			CodexHome:                get("CODEX_HOME"),
			AnthropicAPIKey:          get("ANTHROPIC_API_KEY"),
			ClaudeOAuthToken:         get("CLAUDE_CODE_OAUTH_TOKEN"),
			ClaudeConfigDir:          get("CLAUDE_CONFIG_DIR"),
			GeminiAPIKey:             get("GEMINI_API_KEY"),
			CursorAPIKey:             get("CURSOR_API_KEY"),
			AgentCredentialStore:     get("AGENT_CLI_CREDENTIAL_STORE"),
			AgyForceFileTokenStorage: get("AGY_CLI_FORCE_FILE_TOKEN_STORAGE"),
			DBusSessionBusAddress:    get("DBUS_SESSION_BUS_ADDRESS"),
			XDGRuntimeDir:            get("XDG_RUNTIME_DIR"),
			HomeDir:                  homeDir,
			ConfigDir:                configDir,
			TempDir:                  tempDir,
		},
		govulnDB:  get("GOVULNDB"),
		configDir: configDir,
		cacheDir:  cacheDir,
	}
}

// aiClient constructs an ai.Client backed by e's snapshotted AI environment.
func (e processEnv) aiClient() *ai.Client {
	return &ai.Client{Env: e.ai}
}
