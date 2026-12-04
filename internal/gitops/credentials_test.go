package gitops_test

import (
	"testing"

	"github.com/desynkro/repoherder/internal/gitops"
)

func TestCredentialForPrompt(t *testing.T) {
	credentials := map[string]gitops.Credential{
		"github.com":      {Username: "x-access-token", Token: "github-token"},
		"gitlab.com":      {Username: "oauth2", Token: "gitlab-token"},
		"git.example.com": {Username: "user", Token: "self-hosted-token"},
	}

	cases := map[string]string{
		"Username for 'https://github.com': ":      "x-access-token",
		"Password for 'https://github.com': ":      "github-token",
		"Username for 'https://gitlab.com': ":      "oauth2",
		"Password for 'https://gitlab.com': ":      "gitlab-token",
		"Password for 'https://git.example.com': ": "self-hosted-token",
	}
	for prompt, want := range cases {
		if got := gitops.Answer(prompt, credentials); got != want {
			t.Fatalf("Answer(%q) = %q, want %q", prompt, got, want)
		}
	}
}

func TestCredentialForPromptUsesTokenAsUsername(t *testing.T) {
	credentials := map[string]gitops.Credential{
		"codeberg.org": {Token: "codeberg-token"},
	}
	if got := gitops.Answer("Username for 'https://codeberg.org': ", credentials); got != "codeberg-token" {
		t.Fatalf("username = %q, want the token", got)
	}
	if got := gitops.Answer("Password for 'https://codeberg.org': ", credentials); got != "" {
		t.Fatalf("password = %q, want empty when the token is the username", got)
	}
}

func TestCredentialForPromptNeverCrossesHosts(t *testing.T) {
	credentials := map[string]gitops.Credential{
		"github.com": {Username: "x-access-token", Token: "github-token"},
	}
	if got := gitops.Answer("Password for 'https://gitlab.com': ", credentials); got != "" {
		t.Fatalf("Answer leaked a token to another host: %q", got)
	}
}

func TestDecodeCredentials(t *testing.T) {
	raw := `{"gitlab.com":{"username":"oauth2","token":"secret"}}`
	credentials := gitops.DecodeCredentials(raw)
	if credentials["gitlab.com"].Token != "secret" {
		t.Fatalf("DecodeCredentials = %+v", credentials)
	}
	if got := gitops.DecodeCredentials("not json"); got != nil {
		t.Fatalf("DecodeCredentials(invalid) = %+v, want nil", got)
	}
}
