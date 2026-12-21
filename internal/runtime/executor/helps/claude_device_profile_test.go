package helps

import (
	"context"
	"net/http"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func claudeDeviceHeaders(userAgent string) http.Header {
	return http.Header{
		"User-Agent":                  {userAgent},
		"X-Stainless-Package-Version": {defaultClaudeFingerprintPackageVersion},
		"X-Stainless-Runtime-Version": {defaultClaudeFingerprintRuntimeVersion},
		"X-Stainless-Os":              {"Windows"},
		"X-Stainless-Arch":            {"x64"},
	}
}

func TestResolveClaudeDeviceProfileLocalUsesBaselineForInvalidSignals(t *testing.T) {
	ResetClaudeDeviceProfileCache()
	auth := &cliproxyauth.Auth{ID: "auth-invalid-signals"}
	headers := claudeDeviceHeaders("claude-cli/999.0.0 (external, cli)")
	headers.Set("X-Stainless-Package-Version", "999.0.0")
	headers.Set("X-Stainless-Runtime-Version", "v999.0.0")

	profile := resolveClaudeDeviceProfileLocal(auth, "api-key", headers, nil)
	baseline := defaultClaudeDeviceProfile(nil)
	if profile.UserAgent != baseline.UserAgent || profile.PackageVersion != baseline.PackageVersion || profile.RuntimeVersion != baseline.RuntimeVersion {
		t.Fatalf("invalid profile = %#v, want local baseline %#v", profile, baseline)
	}
}

func TestResolveClaudeDeviceProfileLocalKeepsExactMeasuredSoftwareBaseline(t *testing.T) {
	ResetClaudeDeviceProfileCache()
	auth := &cliproxyauth.Auth{ID: "auth-newer-patch-signals"}
	headers := claudeDeviceHeaders("claude-cli/2.1.322 (external, cli)")

	profile := resolveClaudeDeviceProfileLocal(auth, "api-key", headers, nil)
	baseline := defaultClaudeDeviceProfile(nil)
	if profile.UserAgent != baseline.UserAgent || profile.PackageVersion != baseline.PackageVersion || profile.RuntimeVersion != baseline.RuntimeVersion {
		t.Fatalf("unmeasured profile = %#v, want exact local baseline %#v", profile, baseline)
	}
}

func TestApplyClaudeLegacyDeviceHeadersReplacesInvalidNativeSoftwareSignals(t *testing.T) {
	request, errRequest := http.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages", nil)
	if errRequest != nil {
		t.Fatal(errRequest)
	}
	incoming := claudeDeviceHeaders("claude-cli/999.0.0 (external, cli)")
	incoming.Set("X-Stainless-Package-Version", "999.0.0")
	incoming.Set("X-Stainless-Runtime-Version", "v999.0.0")

	ApplyClaudeLegacyDeviceHeaders(request, incoming, nil, true)

	baseline := defaultClaudeDeviceProfile(nil)
	if got := request.Header.Get("User-Agent"); got != baseline.UserAgent {
		t.Fatalf("User-Agent = %q, want local baseline %q", got, baseline.UserAgent)
	}
	if got := request.Header.Get("X-Stainless-Package-Version"); got != baseline.PackageVersion {
		t.Fatalf("X-Stainless-Package-Version = %q, want %q", got, baseline.PackageVersion)
	}
	if got := request.Header.Get("X-Stainless-Runtime-Version"); got != baseline.RuntimeVersion {
		t.Fatalf("X-Stainless-Runtime-Version = %q, want %q", got, baseline.RuntimeVersion)
	}
}

func TestApplyClaudeLegacyDeviceHeadersAcceptsConfiguredMeasuredBaseline(t *testing.T) {
	request, errRequest := http.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages", nil)
	if errRequest != nil {
		t.Fatal(errRequest)
	}
	cfg := &config.Config{ClaudeHeaderDefaults: config.ClaudeHeaderDefaults{
		UserAgent:      "claude-cli/2.2.0 (external, cli)",
		PackageVersion: "0.95.0",
		RuntimeVersion: "v26.4.0",
		OS:             "MacOS",
		Arch:           "arm64",
	}}
	incoming := claudeDeviceHeaders("claude-cli/2.2.0 (external, cli)")
	incoming.Set("X-Stainless-Package-Version", "0.95.0")
	incoming.Set("X-Stainless-Runtime-Version", "v26.4.0")

	ApplyClaudeLegacyDeviceHeaders(request, incoming, cfg, true)

	if got := request.Header.Get("User-Agent"); got != "claude-cli/2.2.0 (external, cli)" {
		t.Fatalf("User-Agent = %q, want configured measured baseline", got)
	}
	if got := request.Header.Get("X-Stainless-Package-Version"); got != "0.95.0" {
		t.Fatalf("X-Stainless-Package-Version = %q, want 0.95.0", got)
	}
	if got := request.Header.Get("X-Stainless-Runtime-Version"); got != "v26.4.0" {
		t.Fatalf("X-Stainless-Runtime-Version = %q, want v26.4.0", got)
	}
}

func TestApplyClaudeLegacyDeviceHeadersKeepNewerVersionsUsesConfiguredBaseline(t *testing.T) {
	request, errRequest := http.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages", nil)
	if errRequest != nil {
		t.Fatal(errRequest)
	}
	cfg := &config.Config{ClaudeHeaderDefaults: config.ClaudeHeaderDefaults{
		UserAgent:      "claude-cli/2.2.0 (external, cli)",
		PackageVersion: "0.95.0",
		RuntimeVersion: "v26.4.0",
		OS:             "MacOS",
		Arch:           "arm64",
	}}
	incoming := claudeDeviceHeaders("claude-cli/2.2.5 (external, cli)")
	incoming.Set("X-Stainless-Package-Version", "0.128.0")
	incoming.Set("X-Stainless-Runtime-Version", "v26.5.0")

	ApplyClaudeLegacyDeviceHeaders(request, incoming, cfg, true, true)

	if got := request.Header.Get("User-Agent"); got != "claude-cli/2.2.5 (external, cli)" {
		t.Fatalf("User-Agent = %q, want claude-cli/2.2.5 (external, cli)", got)
	}
	if got := request.Header.Get("X-Stainless-Package-Version"); got != "0.128.0" {
		t.Fatalf("X-Stainless-Package-Version = %q, want 0.128.0", got)
	}
	if got := request.Header.Get("X-Stainless-Runtime-Version"); got != "v26.5.0" {
		t.Fatalf("X-Stainless-Runtime-Version = %q, want v26.5.0", got)
	}
}

func TestResolveClaudeDeviceProfilePreservesConfirmedClientAtBaselineVersion(t *testing.T) {
	ResetClaudeDeviceProfileCache()
	auth := &cliproxyauth.Auth{ID: "auth-baseline-entrypoint"}
	headers := claudeDeviceHeaders("claude-cli/2.1.351 (external, cli)")
	headers.Set("X-Stainless-Package-Version", "0.128.0")
	headers.Set("X-Stainless-Runtime-Version", "v26.12.1")

	profile, errProfile := ResolveClaudeDeviceProfileRequired(context.Background(), auth, "api-key", headers, nil)
	if errProfile != nil {
		t.Fatalf("ResolveClaudeDeviceProfileRequired() error = %v", errProfile)
	}
	if profile.UserAgent != "claude-cli/2.1.351 (external, cli)" {
		t.Fatalf("UserAgent = %q, want confirmed cli entrypoint preserved", profile.UserAgent)
	}
	if profile.PackageVersion != "0.128.0" || profile.RuntimeVersion != "v26.12.1" {
		t.Fatalf("software profile = %s/%s, want 0.128.0/v26.12.1", profile.PackageVersion, profile.RuntimeVersion)
	}
}

func TestResolveClaudeDeviceProfileSeparatesVSCodeAgentSDKFromCLI(t *testing.T) {
	ResetClaudeDeviceProfileCache()
	auth := &cliproxyauth.Auth{ID: "auth-subclient-isolation"}

	cliHeaders := claudeDeviceHeaders("claude-cli/2.1.351 (external, cli)")
	cliHeaders.Set("X-Stainless-Package-Version", "0.128.0")
	cliHeaders.Set("X-Stainless-Runtime-Version", "v26.12.1")
	cliProfile, errCLI := ResolveClaudeDeviceProfileRequired(context.Background(), auth, "api-key", cliHeaders, nil)
	if errCLI != nil {
		t.Fatalf("ResolveClaudeDeviceProfileRequired() CLI error = %v", errCLI)
	}

	vscodeUA := "claude-cli/2.1.351 (external, claude-vscode, agent-sdk/0.3.220)"
	vscodeHeaders := claudeDeviceHeaders(vscodeUA)
	vscodeHeaders.Set("X-Stainless-Package-Version", "0.128.0")
	vscodeHeaders.Set("X-Stainless-Runtime-Version", "v26.12.1")
	vscodeProfile, errVSCode := ResolveClaudeDeviceProfileRequired(context.Background(), auth, "api-key", vscodeHeaders, nil)
	if errVSCode != nil {
		t.Fatalf("ResolveClaudeDeviceProfileRequired() VSCode error = %v", errVSCode)
	}

	sdkTSUA := "claude-cli/2.1.351 (external, sdk-ts, agent-sdk/0.3.220)"
	sdkTSHeaders := claudeDeviceHeaders(sdkTSUA)
	sdkTSHeaders.Set("X-Stainless-Package-Version", "0.128.0")
	sdkTSHeaders.Set("X-Stainless-Runtime-Version", "v26.12.1")
	sdkTSProfile, errSDKTS := ResolveClaudeDeviceProfileRequired(context.Background(), auth, "api-key", sdkTSHeaders, nil)
	if errSDKTS != nil {
		t.Fatalf("ResolveClaudeDeviceProfileRequired() sdk-ts error = %v", errSDKTS)
	}

	if cliProfile.UserAgent != "claude-cli/2.1.351 (external, cli)" {
		t.Fatalf("CLI UserAgent = %q, want CLI profile", cliProfile.UserAgent)
	}
	if vscodeProfile.UserAgent != vscodeUA {
		t.Fatalf("VSCode UserAgent = %q, want %q", vscodeProfile.UserAgent, vscodeUA)
	}
	if sdkTSProfile.UserAgent != sdkTSUA {
		t.Fatalf("sdk-ts UserAgent = %q, want %q", sdkTSProfile.UserAgent, sdkTSUA)
	}

	cliProfileAgain, errCLIAgain := ResolveClaudeDeviceProfileRequired(context.Background(), auth, "api-key", cliHeaders, nil)
	if errCLIAgain != nil {
		t.Fatalf("ResolveClaudeDeviceProfileRequired() second CLI error = %v", errCLIAgain)
	}
	if cliProfileAgain.UserAgent != cliProfile.UserAgent {
		t.Fatalf("second CLI UserAgent = %q, want isolated cached %q", cliProfileAgain.UserAgent, cliProfile.UserAgent)
	}
}

func TestResolveClaudeDeviceProfileRequiredKeepsLocalCache(t *testing.T) {
	ResetClaudeDeviceProfileCache()
	auth := &cliproxyauth.Auth{ID: "auth-1"}
	cfg := &config.Config{}

	first, errFirst := ResolveClaudeDeviceProfileRequired(context.Background(), auth, "api-key", claudeDeviceHeaders(defaultClaudeFingerprintUserAgent), cfg)
	if errFirst != nil {
		t.Fatalf("ResolveClaudeDeviceProfileRequired() first error = %v", errFirst)
	}
	second, errSecond := ResolveClaudeDeviceProfileRequired(context.Background(), auth, "api-key", nil, cfg)
	if errSecond != nil {
		t.Fatalf("ResolveClaudeDeviceProfileRequired() second error = %v", errSecond)
	}
	if second.UserAgent != first.UserAgent {
		t.Fatalf("cached UserAgent = %q, want %q", second.UserAgent, first.UserAgent)
	}
}

func TestResolveClaudeDeviceProfileNewerSubclientDoesNotReadCLIBucket(t *testing.T) {
	const name = "local"
	t.Run(name, func(t *testing.T) {
		ResetClaudeDeviceProfileCache()
		t.Cleanup(ResetClaudeDeviceProfileCache)
		auth := &cliproxyauth.Auth{ID: "auth-subclient-newer-" + name}

		cliAgentSDKUA := "claude-cli/2.1.351 (external, cli, agent-sdk/0.3.220)"
		cliProfile, errCLI := ResolveClaudeDeviceProfileRequired(context.Background(), auth, "api-key", claudeDeviceHeaders(cliAgentSDKUA), nil)
		if errCLI != nil {
			t.Fatalf("ResolveClaudeDeviceProfileRequired(cli) error = %v", errCLI)
		}
		if cliProfile.UserAgent != cliAgentSDKUA {
			t.Fatalf("cli UserAgent = %q, want %q", cliProfile.UserAgent, cliAgentSDKUA)
		}

		for _, headerCase := range []struct {
			label   string
			headers http.Header
		}{
			{
				label:   "canonical",
				headers: claudeDeviceHeaders("claude-cli/2.1.331 (external, sdk-cli)"),
			},
			{
				label: "lowercase",
				headers: http.Header{
					"user-agent":                  {"claude-cli/2.1.331 (external, sdk-cli)"},
					"x-stainless-package-version": {defaultClaudeFingerprintPackageVersion},
					"x-stainless-runtime-version": {defaultClaudeFingerprintRuntimeVersion},
					"x-stainless-os":              {"Windows"},
					"x-stainless-arch":            {"x64"},
				},
			},
		} {
			t.Run(headerCase.label, func(t *testing.T) {
				sdkProfile, errSDK := ResolveClaudeDeviceProfileRequired(context.Background(), auth, "api-key", headerCase.headers, nil)
				if errSDK != nil {
					t.Fatalf("ResolveClaudeDeviceProfileRequired(sdk-cli %s) error = %v", headerCase.label, errSDK)
				}
				if sdkProfile.UserAgent != defaultClaudeFingerprintUserAgent {
					t.Fatalf("sdk-cli (%s) fallback UserAgent = %q, want clean baseline %q without cli agent-sdk", headerCase.label, sdkProfile.UserAgent, defaultClaudeFingerprintUserAgent)
				}
				if sdkProfile.Version() != "2.1.351" {
					t.Fatalf("sdkProfile.Version() = %q, want 2.1.351", sdkProfile.Version())
				}
			})
		}
	})
}
