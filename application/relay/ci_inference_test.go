package relay

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The CI workflow proves the platform runs, but until the `inference` job
// existed nothing ever loaded the real PPE weights: every end-to-end run used
// the mock worker. These tests keep that job honest. They check that it still
// exists, that it is still a separate job (a slow 52 MB model download must not
// gate the fast pipeline), that it still asserts on a detection rather than
// only on the model loading, and that the image it asserts on is still there
// with its provenance written down.

const ciWorkflowPath = "../../.github/workflows/ci.yml"

// workflowJob returns the block of a top-level job in the workflow, from its
// two-space key to the next two-space key. The workflow is read as text on
// purpose: the point is to catch a deleted or defanged job, not to re-implement
// a YAML parser.
func workflowJob(t *testing.T, workflow, name string) string {
	t.Helper()
	lines := strings.Split(workflow, "\n")
	start := -1
	for index, line := range lines {
		if line == "  "+name+":" {
			start = index
			continue
		}
		if start >= 0 && index > start && strings.HasPrefix(line, "  ") &&
			!strings.HasPrefix(line, "   ") && strings.HasSuffix(line, ":") {
			return strings.Join(lines[start:index], "\n")
		}
	}
	if start < 0 {
		t.Fatalf("job %q is missing from %s", name, ciWorkflowPath)
	}
	return strings.Join(lines[start:], "\n")
}

func TestCIHasASeparateRealInferenceJob(t *testing.T) {
	raw, err := os.ReadFile(ciWorkflowPath)
	if err != nil {
		t.Fatalf("read workflow: %v", err)
	}
	workflow := string(raw)

	inference := workflowJob(t, workflow, "inference")
	stack := workflowJob(t, workflow, "stack")

	// Separate job: no needs, so it neither waits on the stack job nor makes it
	// wait. A model download that hangs must not hold up the fast pipeline.
	if strings.Contains(inference, "\n    needs:") {
		t.Errorf("the inference job must not depend on another job; it is deliberately separate so a slow model download cannot gate the pipeline")
	}
	if strings.Contains(stack, "\n    needs:") {
		t.Errorf("the stack job must not depend on inference; the fast pipeline is independent of the slow model job")
	}

	// It has to run the model, not just build the image.
	if !strings.Contains(inference, "ppe_smoke.py") {
		t.Errorf("the inference job no longer runs engine/py/ppe_smoke.py")
	}

	// And it has to assert on a detection. Loading without detecting is the
	// failure this job exists to catch.
	if !strings.Contains(inference, "--expect-label") {
		t.Errorf("the inference job no longer asserts on an expected class: a model that loads and returns nothing would pass")
	}
	if !strings.Contains(inference, "--min-confidence") {
		t.Errorf("the inference job no longer states the confidence it asserts at")
	}

	// The demo path stays out of the inference job's assertions: it uses the
	// mock worker, and the fast job must not start depending on model weights.
	if strings.Contains(stack, "ppe_smoke.py") {
		t.Errorf("the stack job runs ppe_smoke.py; the real model belongs in the separate inference job")
	}
}

func TestInferenceFixtureIsDocumented(t *testing.T) {
	fixture := filepath.Join("..", "..", "engine", "py", "fixtures", "ppe_public_domain.jpg")
	info, err := os.Stat(fixture)
	if err != nil {
		t.Fatalf("the inference fixture is missing: %v", err)
	}
	if info.Size() < 20_000 {
		t.Errorf("the inference fixture is only %d bytes; it looks truncated or replaced", info.Size())
	}

	notes, err := os.ReadFile(filepath.Join(filepath.Dir(fixture), "README.md"))
	if err != nil {
		t.Fatalf("the inference fixture has no README: %v", err)
	}
	text := strings.ToLower(string(notes))
	for _, want := range []string{"public domain", "commons.wikimedia.org", "no-safety vest"} {
		if !strings.Contains(text, want) {
			t.Errorf("fixtures/README.md no longer states %q: where the image came from and what it is expected to detect", want)
		}
	}
}
