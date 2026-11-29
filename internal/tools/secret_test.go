package tools

import (
	"strings"
	"testing"
)

func TestSecret(t *testing.T) {
	for _, s := range []string{
		"-----BEGIN OPENSSH PRIVATE KEY-----\nb3Bl", "export KEY=sk-" + strings.Repeat("a1B", 12), "ghp_abcdefghijklmnopqrstuvwxyz0123456789",
		"AKIAIOSFODNN7EXAMPLE", "xoxb-1234567890-abcdefghij", "token hf_abcdefghijklmnopqrstuvwxyzABCDEFGH",
	} {
		if Secret("text", s) == nil {
			t.Errorf("%q should be refused", s)
		}
	}
	for _, s := range []string{"hello world", "ask the desk for a key", "en.wikipedia.org/wiki/Hummingbird", "sk-short", "apt-get install -y curl",
		"https://example.org/?q=skating"} {
		if err := Secret("text", s); err != nil {
			t.Errorf("%q should pass: %v", s, err)
		}
	}
	t.Setenv("BUNSHIN_ALLOW_SECRETS", "1")
	if Secret("text", "AKIAIOSFODNN7EXAMPLE") != nil {
		t.Error("the user can turn the check off")
	}
}
