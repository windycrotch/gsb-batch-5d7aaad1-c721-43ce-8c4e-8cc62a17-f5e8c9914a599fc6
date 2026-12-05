package gitops

import (
	"encoding/json"
	"regexp"
	"strings"
)

// askPassPrompt matches git's credential prompts, for example
// "Username for 'https://github.com': " and
// "Password for 'https://git.example.com': ".
var askPassPrompt = regexp.MustCompile(`^(Username|Password) for 'https://([^']+)'`)

// DecodeCredentials parses the credential map passed through the askpass
// environment. Invalid input yields nil so the helper answers every prompt
// with an empty string instead of guessing.
func DecodeCredentials(raw string) map[string]Credential {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var credentials map[string]Credential
	if err := json.Unmarshal([]byte(raw), &credentials); err != nil {
		return nil
	}
	return credentials
}

// Answer replies to one git credential prompt. The host named in the prompt is
// matched against the configured hosts only, so a credential can never be
// offered to a different server. An empty username means the token itself is
// sent as the username (Gitea/Forgejo style); the matching password prompt is
// then answered with an empty string.
func Answer(prompt string, credentials map[string]Credential) string {
	match := askPassPrompt.FindStringSubmatch(prompt)
	if match == nil {
		return ""
	}
	kind, host := match[1], strings.ToLower(match[2])
	credential, ok := credentials[host]
	if !ok {
		return ""
	}
	if kind == "Username" {
		if credential.Username != "" {
			return credential.Username
		}
		return credential.Token
	}
	if credential.Username == "" {
		// The token already serves as the username; git expects an empty
		// password rather than a second copy of the secret.
		return ""
	}
	return credential.Token
}
