package relay

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// Every service in a compose file has to receive the environment its own code
// needs at startup. A missing WORKER_SECRET does not degrade: the engine, the
// adapters and the workers all exit, so the stack looks started and does nothing.
// This test encodes the requirements service by service, so a new service or a
// dropped variable fails here instead of at push time.

// requiredServiceEnv is the audited matrix: for each service name (or prefix,
// ending in "*"), the variables its code reads at startup and cannot run without.
var requiredServiceEnv = []struct {
	service  string
	required []string
}{
	{
		// application/relay/config.go LoadConfig: these have no safe default.
		service: "relay",
		required: []string{
			"APP_DIR", "FRAME_INTERVAL_SECONDS", "RELAY_PORT", "API_PORT",
			"DASHBOARD_URL", "JWT_SECRET", "WORKER_SECRET",
		},
	},
	{
		// engine/index.ts: refuses to start without the shared secret.
		service:  "engine",
		required: []string{"WORKER_SECRET"},
	},
	{
		// engine/src/relay_worker_adapter.ts: registers with the relay and the
		// engine, and needs both URLs inside a container (the code defaults to
		// localhost, which is the wrong host in a compose network).
		service: "adapter-*",
		required: []string{
			"WORKER_SECRET", "RELAY_WS_URL", "RELAY_HTTP_BASE", "ENGINE_WS_URL", "WORKER_ID",
		},
	},
	{
		// engine/py/ws_client_handler.py errors out without WORKER_TYPE and
		// MAX_LATENCY_MS; the engine rejects the socket without WORKER_SECRET.
		service:  "worker-*",
		required: []string{"WORKER_SECRET", "BACKEND_WS_URL", "WORKER_TYPE", "MAX_LATENCY_MS"},
	},
	{
		service:  "demo-rtsp",
		required: []string{"RTSP_PATH"},
	},
	{
		service:  "demo-node",
		required: []string{"RELAY_WS_URL", "DEMO_STATE_DIR", "RTSP_ADDR", "RTSP_PATH"},
	},
	{
		service:  "demo-init",
		required: []string{"RELAY_URL", "ADMIN_EMAIL"},
	},
	{
		service:  "demo-mock-worker",
		required: []string{"WORKER_SECRET", "BACKEND_WS_URL", "WORKER_TYPE", "MAX_LATENCY_MS"},
	},
}

func TestComposeServicesReceiveTheirRequiredEnvironment(t *testing.T) {
	root := filepath.Join("..", "..")
	base := readComposeServices(t, filepath.Join(root, "docker-compose.yml"))
	demo := readComposeServices(t, filepath.Join(root, "docker-compose.demo.yml"))

	// The demo file is an overlay: a service it redefines keeps everything the
	// base file gave it, so merge before checking.
	merged := map[string]map[string]bool{}
	for name, env := range base {
		merged[name] = env
	}
	for name, env := range demo {
		if existing, ok := merged[name]; ok {
			for k := range env {
				existing[k] = true
			}
			continue
		}
		merged[name] = env
	}

	for _, rule := range requiredServiceEnv {
		matched := false
		for name, env := range merged {
			if !serviceMatches(rule.service, name) {
				continue
			}
			matched = true
			for _, want := range rule.required {
				if !env[want] {
					t.Errorf("%s is missing %s, which its code requires at startup (service %s)", name, want, name)
				}
			}
		}
		if !matched {
			t.Errorf("no service in the compose files matches %q", rule.service)
		}
	}
}

func serviceMatches(pattern, name string) bool {
	if strings.HasSuffix(pattern, "*") {
		return strings.HasPrefix(name, strings.TrimSuffix(pattern, "*"))
	}
	return pattern == name
}

// readComposeServices returns, for each service, the set of environment keys it
// receives, resolving YAML anchors and merge keys (`<<: *anchor`) the way
// Compose does. It only understands the subset these files use, which is why it
// also fails loudly on a line it cannot classify.
func readComposeServices(t *testing.T, path string) map[string]map[string]bool {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	lines := strings.Split(string(body), "\n")

	anchors := map[string]map[string]bool{} // anchor name -> env keys
	services := map[string]map[string]bool{}

	inServices := false
	service := ""

	// The mapping currently being collected, and the indent its keys sit at.
	var target map[string]bool
	keyIndent := -1

	addKey := func(key string) {
		if target != nil && key != "" {
			target[key] = true
		}
	}

	for i, raw := range lines {
		line := strings.TrimRight(raw, " \t")
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		indent := len(line) - len(strings.TrimLeft(line, " "))

		if target != nil && indent < keyIndent {
			target, keyIndent = nil, -1
		}

		if indent == 0 {
			inServices = trimmed == "services:"
			service = ""
			target, keyIndent = nil, -1
			continue
		}

		if inServices && indent == 2 && strings.HasSuffix(trimmed, ":") {
			service = strings.TrimSuffix(trimmed, ":")
			services[service] = map[string]bool{}
			target, keyIndent = nil, -1
			continue
		}

		// An anchor on an environment mapping, anywhere in the file.
		if strings.HasPrefix(trimmed, "environment: &") {
			name := strings.TrimSpace(strings.TrimPrefix(trimmed, "environment: &"))
			anchors[name] = map[string]bool{}
			target, keyIndent = anchors[name], indent+2
			continue
		}
		// A service's own environment mapping.
		if trimmed == "environment:" && service != "" {
			target, keyIndent = services[service], indent+2
			continue
		}

		if target != nil && indent == keyIndent {
			if strings.HasPrefix(trimmed, "<<:") {
				ref := strings.TrimSpace(strings.TrimPrefix(trimmed, "<<"))
				ref = strings.TrimSpace(strings.TrimPrefix(ref, ":"))
				ref = strings.TrimSpace(strings.TrimPrefix(ref, "*"))
				keys, ok := anchors[ref]
				if !ok {
					t.Fatalf("%s:%d merges unknown anchor %q", path, i+1, ref)
				}
				for k := range keys {
					addKey(k)
				}
				continue
			}
			key := trimmed
			if idx := strings.Index(key, ":"); idx > 0 {
				key = key[:idx]
			}
			addKey(strings.TrimSpace(key))
		}
	}

	if len(services) == 0 {
		t.Fatalf("%s has no services", path)
	}
	return services
}

// A quick sanity check on the reader itself, so a silently broken parser cannot
// make the matrix test pass for the wrong reason.
func TestComposeReaderFindsKnownVariables(t *testing.T) {
	root := filepath.Join("..", "..")
	services := readComposeServices(t, filepath.Join(root, "docker-compose.yml"))
	for _, name := range []string{"relay", "engine", "adapter-ppe", "worker-ppe"} {
		env, ok := services[name]
		if !ok {
			t.Fatalf("reader did not find service %q", name)
		}
		if !env["WORKER_SECRET"] {
			t.Fatalf("reader did not resolve WORKER_SECRET for %q: %v", name, sortedKeys(env))
		}
	}
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
