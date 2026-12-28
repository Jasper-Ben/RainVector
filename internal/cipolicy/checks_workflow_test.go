// SPDX-License-Identifier: MIT

// The advisory checks workflow (issue #23) is configuration, and
// configuration drifts. These tests read the workflow file the way GitHub's
// runner reads it — as parsed data, not as text — and pin the three promises
// the ticket made: it is advisory, it is read-only, and it runs the flake's
// own check derivations rather than a second implementation of them.
package cipolicy

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// loadChecksWorkflow parses the advisory workflow as YAML and returns its
// mapping root, the same document a runner acts on.
func loadChecksWorkflow(t *testing.T) *yaml.Node {
	t.Helper()
	path := filepath.Join("..", "..", ".github", "workflows", "checks.yml")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read the advisory workflow: %v", err)
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		t.Fatalf("the advisory workflow is not valid YAML: %v", err)
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		t.Fatalf("expected a mapping root, got kind %d", doc.Kind)
	}
	return doc.Content[0]
}

// walk visits every node of n's document tree. Aliases need no special
// case: the node an alias points at sits in the tree where its anchor was
// defined, so a plain descent sees every value there is.
func walk(n *yaml.Node, visit func(*yaml.Node)) {
	if n == nil {
		return
	}
	visit(n)
	switch n.Kind {
	case yaml.DocumentNode, yaml.SequenceNode:
		for _, child := range n.Content {
			walk(child, visit)
		}
	case yaml.MappingNode:
		for i := 0; i+1 < len(n.Content); i += 2 {
			walk(n.Content[i], visit)
			walk(n.Content[i+1], visit)
		}
	}
}

func mapChild(n *yaml.Node, key string) *yaml.Node {
	if n == nil || n.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Kind == yaml.ScalarNode && n.Content[i].Value == key {
			return n.Content[i+1]
		}
	}
	return nil
}

func mapKeys(n *yaml.Node) []string {
	var keys []string
	if n != nil && n.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(n.Content); i += 2 {
			if n.Content[i].Kind == yaml.ScalarNode {
				keys = append(keys, n.Content[i].Value)
			}
		}
	}
	return keys
}

func eachJob(t *testing.T, root *yaml.Node, visit func(name string, job *yaml.Node)) {
	t.Helper()
	jobs := mapChild(root, "jobs")
	if jobs == nil || jobs.Kind != yaml.MappingNode {
		t.Fatal("the workflow declares no jobs")
	}
	for i := 0; i+1 < len(jobs.Content); i += 2 {
		visit(jobs.Content[i].Value, jobs.Content[i+1])
	}
}

// TestChecksWorkflowTriggersAreAdvisory pins the trigger set: the workflow
// reports on pull requests and on the develop branch, a maintainer can start
// it by hand, and nothing else — every other trigger (tags, releases,
// schedules, calls from other workflows) would move it onto a path this
// ticket says it must stay off.
func TestChecksWorkflowTriggersAreAdvisory(t *testing.T) {
	root := loadChecksWorkflow(t)
	on := mapChild(root, "on")
	if on == nil {
		// A YAML 1.1 reader would spell the key "true"; accept only "on".
		if mapChild(root, "true") != nil {
			t.Fatal(`triggers must be under the key "on", which YAML 1.2 keeps a string`)
		}
		t.Fatal("the workflow declares no triggers")
	}
	if mapChild(on, "pull_request") == nil {
		t.Error(`"pull_request" must trigger the advisory workflow so its outcome is visible where work is reviewed`)
	}
	if mapChild(on, "workflow_dispatch") == nil {
		t.Error(`"workflow_dispatch" must let a maintainer start an advisory run`)
	}
	if push := mapChild(on, "push"); push != nil {
		if mapChild(push, "tags") != nil {
			t.Error("a push trigger must not select tags; the release workflow owns tag runs")
		}
		branches := mapChild(push, "branches")
		if branches == nil {
			t.Error("a push trigger must name its branches; pushing a bare push:{} puts every branch on a hosted run")
		} else {
			for _, b := range branches.Content {
				if b.Kind != yaml.ScalarNode || b.Value != "develop" {
					t.Errorf("push trigger selects branch %q; only develop belongs to the advisory run", b.Value)
				}
			}
		}
	}
	for _, key := range mapKeys(on) {
		if !slices.Contains([]string{"pull_request", "push", "workflow_dispatch"}, key) {
			t.Errorf("trigger %q is not an advisory one; it would put this workflow on a path it must stay off", key)
		}
	}
}

// TestChecksWorkflowPermissionsAreReadOnly pins the second acceptance
// criterion: read-only repository permissions, no environment (the door a
// secret or a deployment gate enters through), no credential of any kind in
// any expression, and no job that may run forever.
func TestChecksWorkflowPermissionsAreReadOnly(t *testing.T) {
	root := loadChecksWorkflow(t)
	if perms := mapChild(root, "permissions"); perms != nil {
		readOnlyPermissions(t, "top-level permissions", perms)
	}
	eachJob(t, root, func(name string, job *yaml.Node) {
		if mapChild(job, "permissions") == nil {
			t.Errorf("job %q must name its permissions; an omitted block inherits the workflow default", name)
		} else {
			readOnlyPermissions(t, "job "+name, mapChild(job, "permissions"))
		}
		if mapChild(job, "environment") != nil {
			t.Errorf("job %q joins an environment; environments are where secrets and gates attach, and this workflow may have neither", name)
		}
		if mapChild(job, "timeout-minutes") == nil {
			t.Errorf("job %q sets no timeout; an advisory run must not linger for hours", name)
		}
	})
	walk(root, func(n *yaml.Node) {
		if n.Kind != yaml.ScalarNode {
			return
		}
		for _, forbidden := range []string{"secrets.", "github.token"} {
			if strings.Contains(n.Value, forbidden) {
				t.Errorf("the workflow references %q; it never needs a credential, hosted or otherwise", forbidden)
			}
		}
	})
}

func readOnlyPermissions(t *testing.T, where string, perms *yaml.Node) {
	t.Helper()
	switch perms.Kind {
	case yaml.MappingNode:
		for i := 0; i+1 < len(perms.Content); i += 2 {
			scope, mode := perms.Content[i].Value, perms.Content[i+1].Value
			if mode != "read" {
				t.Errorf("%s grants %s:%s; every permission this workflow may hold is read", where, scope, mode)
			}
		}
	case yaml.ScalarNode:
		if perms.Value != "none" && perms.Value != "read-all" {
			t.Errorf("%s is %q; only none or read-all is a read-only grant", where, perms.Value)
		}
	default:
		t.Errorf("%s must be a mapping or a preset string", where)
	}
}

// TestChecksWorkflowRunsTheFlakeChecks pins the first acceptance criterion:
// the workflow runs the contributor's own command — `nix flake check`, the
// pinned lockfile and all — and no second test implementation for GitHub.
// A named list of checks would be a second contract that can quietly
// shrink, and a substring match would let one weakening flag (--no-build
// evaluates everything and runs nothing) masquerade as the real thing, so
// the step must be the command verbatim; any stray `nix build` may still
// name only checks.* derivations. No step invokes the Go toolchain itself,
// the Nix installer is the pinned action the release workflow already
// uses, and the checkout hands no credential to the working tree.
func TestChecksWorkflowRunsTheFlakeChecks(t *testing.T) {
	const driverCommand = "nix flake check --no-update-lock-file --print-build-logs"
	root := loadChecksWorkflow(t)
	nixBuild := regexp.MustCompile(`nix\s+build\b`)
	nixFlakeCheck := regexp.MustCompile(`nix\s+flake\s+check\b`)
	directGo := regexp.MustCompile(`(^|[\s;&|(])go\s+(build|vet|test|fmt)\b`)
	ranDriver := false
	installedPinnedNix := false
	eachJob(t, root, func(name string, job *yaml.Node) {
		steps := mapChild(job, "steps")
		if steps == nil || steps.Kind != yaml.MappingNode && steps.Kind != yaml.SequenceNode {
			t.Fatalf("job %q has no step list", name)
		}
		for _, step := range steps.Content {
			uses := mapChild(step, "uses")
			run := mapChild(step, "run")
			if uses != nil && uses.Kind == yaml.ScalarNode {
				if strings.HasPrefix(uses.Value, "actions/checkout@") {
					if pc := mapChild(mapChild(step, "with"), "persist-credentials"); pc == nil || pc.Value != "false" {
						t.Errorf("the checkout step of job %q must set persist-credentials: false; the runner has no business holding a git credential", name)
					}
				}
				if strings.HasPrefix(uses.Value, "cachix/install-nix-action@") {
					installedPinnedNix = true
				}
			}
			if run != nil && run.Kind == yaml.ScalarNode {
				body := run.Value
				if directGo.MatchString(body) {
					t.Errorf("a step of job %q calls the Go toolchain directly; tools/check.sh and the flake hold the checks, and this workflow must not reimplement them", name)
				}
				if nixBuild.MatchString(body) && !strings.Contains(body, "#checks.") {
					t.Errorf("a step of job %q runs a nix build that names no checks.* derivation; run a flake check entry point, not an ad-hoc build", name)
				}
				if (nixBuild.MatchString(body) || nixFlakeCheck.MatchString(body)) && !strings.Contains(body, "--no-update-lock-file") {
					t.Errorf("a step of job %q resolves the flake without --no-update-lock-file; an uncommitted lock resolution must never be what CI tested", name)
				}
				if nixFlakeCheck.MatchString(body) {
					if strings.TrimSpace(body) != driverCommand {
						t.Errorf("a step of job %q runs something other than the contributor's command; the step must be exactly %q, so no flag can weaken what the advisory run proves", name, driverCommand)
					}
					ranDriver = true
				}
			}
		}
	})
	if !ranDriver {
		t.Error(`the workflow runs no verbatim "nix flake check"; a hand-picked list of named checks is a second contract that can quietly shrink away from the local driver's`)
	}
	if !installedPinnedNix {
		t.Error(`the workflow must install Nix with the pinned cachix/install-nix-action@vN the release workflow already uses`)
	}
}
