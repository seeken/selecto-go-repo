package repo_test

import (
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"
)

// TestMain ends the run if the server's URL has no host or port. The driver fills those
// in with the server at the default port of this machine, and the tests create and drop
// objects. Without a URL, the tests that need a server are skipped.
func TestMain(m *testing.M) {
	if !namesServer(os.Getenv("SELECTO_GO_REPO_POSTGRES_URL")) {
		fmt.Fprintln(os.Stderr, "SELECTO_GO_REPO_POSTGRES_URL must be a URL with a host and a port")
		os.Exit(2)
	}
	os.Exit(m.Run())
}

func namesServer(address string) bool {
	address = strings.TrimSpace(address)
	parsed, err := url.Parse(address)
	return address == "" || err == nil && parsed.Hostname() != "" && parsed.Port() != ""
}

func TestNamesServer(t *testing.T) {
	for address, named := range map[string]bool{
		"": true, " ": true, "postgres://u:p@127.0.0.1:55432/test": true,
		"postgres://127.0.0.1/test": false, "postgres://:55432/test": false, "postgres:///test": false, "host=127.0.0.1 port=55432": false,
	} {
		if namesServer(address) != named {
			t.Errorf("%q", address)
		}
	}
}
