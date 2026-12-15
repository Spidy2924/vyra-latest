package relay

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The generated first-run admin password goes to a 0600 file and nowhere else.
// Docs kept drifting back to "read it from the relay log", which is wrong and
// sends people looking for a line that is deliberately never written. This test
// fails if that phrasing comes back.
func TestDocsDoNotPointAtTheLogForTheFirstRunPassword(t *testing.T) {
	root := filepath.Join("..", "..")
	files := []string{
		".env.example",
		"README.md",
		"DOCKER_COMPOSE_GUIDE.md",
		"docker-compose.yml",
		"docker-compose.demo.yml",
		"demo/run-demo.sh",
	}
	banned := []string{
		"printed in the relay log",
		"printed once in the relay log",
		"password from the relay log",
		"logs relay | grep -i bootstrap",
	}

	for _, name := range files {
		body, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		lower := strings.ToLower(string(body))
		for _, phrase := range banned {
			if strings.Contains(lower, phrase) {
				t.Fatalf("%s still tells the reader to get the first-run password from the log (%q); it is only written to $APP_DIR/first-run-admin.txt", name, phrase)
			}
		}
	}
}

// Every compose file has to stay parseable. A required variable that lands at
// the wrong indent breaks the file, and that is easy to do with a scripted edit.
func TestComposeFilesLookWellFormed(t *testing.T) {
	root := filepath.Join("..", "..")
	for _, name := range []string{"docker-compose.yml", "docker-compose.demo.yml", "docker-compose.resilient.yml"} {
		body, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		lines := strings.Split(string(body), "\n")
		for i, line := range lines {
			trimmed := strings.TrimSpace(line)
			if trimmed == "" || strings.HasPrefix(trimmed, "#") {
				continue
			}
			fields := strings.Fields(trimmed)
			if len(fields) == 0 {
				continue
			}
			if strings.HasSuffix(fields[0], ":") && !strings.HasPrefix(line, " ") && !strings.HasPrefix(line, "\t") {
				if !isTopLevelComposeKey(trimmed) {
					t.Fatalf("%s:%d looks like a mapping key at column 0: %q", name, i+1, trimmed)
				}
			}
		}
		if !strings.Contains(string(body), "services:") {
			t.Fatalf("%s has no services block", name)
		}
	}
}

func isTopLevelComposeKey(line string) bool {
	key := strings.Fields(line)[0]
	switch key {
	case "services:", "networks:", "volumes:", "secrets:", "configs:", "version:", "name:":
		return true
	}
	return strings.HasPrefix(key, "x-")
}
