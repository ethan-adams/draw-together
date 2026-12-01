package main

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

func readRepoFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile("../../" + path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// The local stack has a fixed database password, a Redis with no password,
// and gateways that trust X-Forwarded-For. None of it may listen beyond the
// machine it runs on.
func TestDevComposePublishesOnLoopbackOnly(t *testing.T) {
	compose := readRepoFile(t, "docker-compose.yml")
	ports := regexp.MustCompile(`(?m)^\s+- "([^"]*\d+:\d+)"\s*$`).FindAllStringSubmatch(compose, -1)
	if len(ports) == 0 {
		t.Fatal("found no published ports; has the file changed shape?")
	}
	for _, p := range ports {
		if !strings.HasPrefix(p[1], "127.0.0.1:") {
			t.Errorf("port %q is published on every interface", p[1])
		}
	}
}

// On the shared production box every container needs a memory and process
// ceiling, and only the proxy may publish ports.
func TestProdComposeBoundsEveryContainer(t *testing.T) {
	compose := readRepoFile(t, "deploy/prod/docker-compose.yml")
	_, services, ok := strings.Cut(compose, "\nservices:\n")
	if !ok {
		t.Fatal("no services section")
	}
	services, _, _ = strings.Cut(services, "\nvolumes:\n")
	blocks := regexp.MustCompile(`(?m)^  (\w+):\n`).FindAllStringSubmatchIndex(services, -1)
	if len(blocks) != 5 {
		t.Fatalf("found %d services, want 5", len(blocks))
	}
	for i, b := range blocks {
		name := services[b[2]:b[3]]
		end := len(services)
		if i+1 < len(blocks) {
			end = blocks[i+1][0]
		}
		body := services[b[1]:end]
		bounded := strings.Contains(body, "mem_limit:") && strings.Contains(body, "pids_limit:")
		if strings.Contains(body, "<<: *gateway-limits") {
			bounded = strings.Contains(compose, "x-gateway-limits: &gateway-limits\n  mem_limit:") &&
				strings.Contains(compose, "\n  pids_limit:")
		}
		if !bounded {
			t.Errorf("service %s has no mem_limit and pids_limit", name)
		}
		if strings.Contains(body, "\n    ports:") && name != "caddy" {
			t.Errorf("service %s publishes a port; only caddy may", name)
		}
	}
	for _, want := range []string{"MAX_CONNS:", "MAX_STORE_MB:", "MAX_CONNS_PER_IP:", "DRAW_ENV: production"} {
		if !strings.Contains(compose, want) {
			t.Errorf("gateway environment is missing %s", want)
		}
	}
}

// bootstrap.sh writes the database password and the admin token to .env.
func TestBootstrapKeepsEnvFilePrivate(t *testing.T) {
	script := readRepoFile(t, "deploy/prod/bootstrap.sh")
	if !strings.Contains(script, "umask 077") || !strings.Contains(script, "chmod 600 .env") {
		t.Error(".env is created readable by every user on the box")
	}
}

// The image must be built from the lockfile, not from whatever versions the
// registry serves on the day.
func TestImageInstallsFromTheLockfile(t *testing.T) {
	dockerfile := readRepoFile(t, "Dockerfile")
	if strings.Contains(dockerfile, "npm install") || !strings.Contains(dockerfile, "npm ci") {
		t.Error("Dockerfile does not use npm ci")
	}
}

// Workflow steps run third-party code with the repository checked out. Pin
// each one to a commit, and do not leave the token in the checkout.
func TestWorkflowsPinActionsAndDropCredentials(t *testing.T) {
	for _, path := range []string{".github/workflows/ci.yml", ".github/workflows/codeql.yml"} {
		wf := readRepoFile(t, path)
		for _, m := range regexp.MustCompile(`uses:\s*(\S+)`).FindAllStringSubmatch(wf, -1) {
			if !regexp.MustCompile(`@[0-9a-f]{40}$`).MatchString(m[1]) {
				t.Errorf("%s: %s is not pinned to a commit", path, m[1])
			}
		}
		checkouts := strings.Count(wf, "actions/checkout@")
		if n := strings.Count(wf, "persist-credentials: false"); n != checkouts {
			t.Errorf("%s: %d of %d checkouts drop the token", path, n, checkouts)
		}
		if regexp.MustCompile(`pull_request_target|\$\{\{\s*github\.(event|head_ref)`).MatchString(wf) {
			t.Errorf("%s: uses pull_request_target or puts event text into a step", path)
		}
	}
}

func TestParseLimit(t *testing.T) {
	if n, err := parseLimit("", 7, 0); err != nil || n != 7 {
		t.Errorf("unset: got %d, %v", n, err)
	}
	if n, err := parseLimit("12", 7, 0); err != nil || n != 12 {
		t.Errorf("12: got %d, %v", n, err)
	}
	for _, bad := range []string{"-1", "lots", "1.5", " "} {
		if _, err := parseLimit(bad, 7, 0); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
	if _, err := parseLimit("0", 7, 1); err == nil {
		t.Error("0 was accepted where the minimum is 1")
	}
}
