package main

import (
	"fmt"
	"os"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

type workflowJob struct {
	Needs       any               `yaml:"needs"`
	Environment any               `yaml:"environment"`
	Continue    bool              `yaml:"continue-on-error"`
	Permissions map[string]string `yaml:"permissions"`
	Uses        string            `yaml:"uses"`
	Outputs     map[string]string `yaml:"outputs"`
	Steps       []struct {
		ID   string            `yaml:"id"`
		Uses string            `yaml:"uses"`
		With map[string]string `yaml:"with"`
	} `yaml:"steps"`
}

func readJobs(t *testing.T, name string) (map[string]workflowJob, map[string]string) {
	t.Helper()
	data, err := os.ReadFile("../../.github/workflows/" + name)
	if err != nil {
		t.Fatal(err)
	}
	var w struct {
		Jobs map[string]workflowJob `yaml:"jobs"`
	}
	var text struct {
		Jobs map[string]yaml.Node `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(data, &w); err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(data, &text); err != nil {
		t.Fatal(err)
	}
	texts := map[string]string{}
	for job, node := range text.Jobs {
		out, err := yaml.Marshal(&node)
		if err != nil {
			t.Fatal(err)
		}
		texts[job] = string(out)
	}
	return w.Jobs, texts
}

// GitHub refuses to start a called workflow with a job that asks for more than
// its caller has, even one that would be skipped: no job of /ok-to-test runs then.
func TestOkToTestGrantsWhatE2EJobsAskFor(t *testing.T) {
	jobs, _ := readJobs(t, "e2e.yml")
	callers, _ := readJobs(t, "e2e-ok-to-test.yml")
	caller := callers["run"]
	if caller.Uses != "./.github/workflows/e2e.yml" {
		t.Fatalf("run calls %q", caller.Uses)
	}
	rank := map[string]int{"read": 1, "write": 2}
	for name, job := range jobs {
		for scope, want := range job.Permissions {
			if rank[caller.Permissions[scope]] < rank[want] {
				t.Errorf("%s needs %s: %s, the caller has %q", name, scope, want, caller.Permissions[scope])
			}
		}
	}
}

// The plan and its comparison are reports. The live job must run as if they
// were not there, and they must have nothing worth stealing.
func TestReportJobsStayApartFromTheLiveJob(t *testing.T) {
	jobs, texts := readJobs(t, "e2e.yml")
	reports := map[string]bool{"behaviour-plan": true, "behaviour-comparison": true}
	for name, job := range jobs {
		if !reports[name] {
			if needs := fmt.Sprint(job.Needs); strings.Contains(needs, "behaviour-plan") || strings.Contains(needs, "behaviour-comparison") {
				t.Errorf("%s needs %s", name, needs)
			}
			continue
		}
		delete(reports, name)
		if !job.Continue || job.Environment != nil || strings.Contains(texts[name], "secrets") {
			t.Errorf("%s: continue-on-error %v, environment %v, or a secret", name, job.Continue, job.Environment)
		}
		for scope, level := range job.Permissions {
			if level != "read" {
				t.Errorf("%s has %s: %s", name, scope, level)
			}
		}
	}
	if len(reports) > 0 {
		t.Errorf("not found: %v", reports)
	}

	// By ID only: a name or a pattern can match another attempt's artifact.
	want := map[string]bool{"${{ needs.behaviour-plan.outputs.artifact }}": true, "${{ needs.behaviour.outputs.artifact }}": true}
	for _, step := range jobs["behaviour-comparison"].Steps {
		if strings.HasPrefix(step.Uses, "actions/download-artifact@") {
			if !want[step.With["artifact-ids"]] || step.With["name"]+step.With["pattern"] != "" {
				t.Errorf("downloads %v", step.With)
			}
			delete(want, step.With["artifact-ids"])
		}
	}
	if len(want) > 0 {
		t.Errorf("does not download %v", want)
	}
	for _, name := range []string{"behaviour", "behaviour-plan"} {
		id := strings.TrimSuffix(strings.TrimPrefix(jobs[name].Outputs["artifact"], "${{ steps."), ".outputs.artifact-id }}")
		found := false
		for _, step := range jobs[name].Steps {
			found = found || step.ID == id && strings.HasPrefix(step.Uses, "actions/upload-artifact@")
		}
		if !found {
			t.Errorf("%s: its artifact is not the ID of an upload step: %q", name, jobs[name].Outputs["artifact"])
		}
	}
}
