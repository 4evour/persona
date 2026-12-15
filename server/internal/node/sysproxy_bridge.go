package node

import (
	"context"

	"github.com/nwverse/persona/server/internal/node/sysproxy"
)

const loopbackNoProxy = sysproxy.LoopbackNoProxy

var shellProxyEnvClear = sysproxy.ShellProxyEnvClear

func withSystemProxyEnv(ctx context.Context, base []string) []string {
	return sysproxy.WithSystemProxyEnv(ctx, base)
}
func withShellProxyEnv(ctx context.Context, base []string) []string {
	return sysproxy.WithShellProxyEnv(ctx, base)
}
func setEnvVar(env []string, key, value string) []string { return sysproxy.SetEnvVar(env, key, value) }
func validateShellProxyURL(raw string) string            { return sysproxy.ValidateShellProxyURL(raw) }
func hasUnsafeASCII(s string) bool                       { return sysproxy.HasUnsafeASCII(s) }
func sanitizeShellNoProxy(raw string) string             { return sysproxy.SanitizeShellNoProxy(raw) }
func hasExplicitProxyEnv(env []string) bool              { return sysproxy.HasExplicitProxyEnv(env) }
