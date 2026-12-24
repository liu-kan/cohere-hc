package domain

import (
	"fmt"
	"strings"
	"time"
)

// BundleInput references one approved local file path (either direct shared mount or staged copy).
type BundleInput struct {
	LogicalURI string `json:"logical_uri"`
	LocalPath  string `json:"local_path"`
	SHA256     string `json:"sha256,omitempty"`
	SizeBytes  int64  `json:"size_bytes,omitempty"`
	SourceMode string `json:"source_mode"` // "direct_mount" or "authorized_staging"
}

// BundleUpstreamSummary carries concise metadata from completed upstream tasks without dumping chat transcripts.
type BundleUpstreamSummary struct {
	TaskID     string `json:"task_id"`
	Title      string `json:"title"`
	ArtifactID string `json:"artifact_id"`
	LogicalURI string `json:"logical_uri"`
	SHA256     string `json:"sha256"`
	Summary    string `json:"summary,omitempty"`
}

// ContextBundle is the reference-first read-only brief written before launching an Attempt.
type ContextBundle struct {
	SchemaVersion    string                  `json:"schema_version"`
	GeneratedAt      time.Time               `json:"generated_at"`
	ProjectID        string                  `json:"project_id"`
	PlanRevisionID   string                  `json:"plan_revision_id"`
	TaskID           string                  `json:"task_id"`
	TaskTitle        string                  `json:"task_title"`
	AttemptID        string                  `json:"attempt_id"`
	Epoch            int64                   `json:"epoch"`
	HostID           string                  `json:"host_id"`
	Restricted       bool                    `json:"restricted"`
	Workdir          string                  `json:"workdir"`
	StagingOutputDir string                  `json:"staging_output_dir"`
	Inputs           []BundleInput           `json:"inputs"`
	ExpectedOutputs  []TaskOutput            `json:"expected_outputs"`
	Upstream         []BundleUpstreamSummary `json:"upstream,omitempty"`
	VerifyCommand    []string                `json:"verify_command,omitempty"`
	Notice           string                  `json:"notice"`
}

// BuildContextBundle constructs a reference-first ContextBundle for a task attempt.
func BuildContextBundle(
	task Task,
	attempt Attempt,
	workdir string,
	stagingOutputDir string,
	inputs []BundleInput,
	upstream []BundleUpstreamSummary,
) ContextBundle {
	notice := "Reference-first context bundle. Write outputs into staging_output_dir or declared output paths; do not leak restricted inputs outside authorized hosts."
	if task.Restricted {
		notice = "RESTRICTED TASK: Only approved inputs listed below are authorized on this host. Do not exfiltrate raw restricted files in logs, prompts, or external services."
	}
	return ContextBundle{
		SchemaVersion:    "cohere-hc/context-bundle/v1",
		GeneratedAt:      time.Now().UTC(),
		ProjectID:        task.ProjectID,
		PlanRevisionID:   task.PlanRevisionID,
		TaskID:           task.ID,
		TaskTitle:        task.Title,
		AttemptID:        attempt.ID,
		Epoch:            attempt.Epoch,
		HostID:           attempt.HostID,
		Restricted:       task.Restricted,
		Workdir:          workdir,
		StagingOutputDir: stagingOutputDir,
		Inputs:           inputs,
		ExpectedOutputs:  task.Outputs,
		Upstream:         upstream,
		VerifyCommand:    task.VerifyCommand,
		Notice:           notice,
	}
}

// RenderBriefMarkdown renders a concise human- and agent-readable BRIEF.md from a ContextBundle.
func RenderBriefMarkdown(b ContextBundle) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "# Task Brief: %s\n\n", b.TaskTitle)
	fmt.Fprintf(&sb, "- Project: `%s`\n", b.ProjectID)
	fmt.Fprintf(&sb, "- Task: `%s` (PlanRevision `%s`)\n", b.TaskID, b.PlanRevisionID)
	fmt.Fprintf(&sb, "- Attempt: `%s` (Epoch `%d`, Host `%s`)\n", b.AttemptID, b.Epoch, b.HostID)
	fmt.Fprintf(&sb, "- Restricted: `%t`\n", b.Restricted)
	fmt.Fprintf(&sb, "- Workdir: `%s`\n", b.Workdir)
	fmt.Fprintf(&sb, "- Staging Output Dir: `%s`\n\n", b.StagingOutputDir)

	fmt.Fprintf(&sb, "> %s\n\n", b.Notice)

	sb.WriteString("## Approved Inputs\n")
	if len(b.Inputs) == 0 {
		sb.WriteString("- (none)\n")
	} else {
		for _, in := range b.Inputs {
			fmt.Fprintf(&sb, "- `%s` -> `%s` (mode=%s", in.LogicalURI, in.LocalPath, in.SourceMode)
			if in.SHA256 != "" {
				fmt.Fprintf(&sb, ", sha256=%s", in.SHA256)
			}
			sb.WriteString(")\n")
		}
	}

	sb.WriteString("\n## Expected Outputs\n")
	if len(b.ExpectedOutputs) == 0 {
		sb.WriteString("- (none declared)\n")
	} else {
		for _, out := range b.ExpectedOutputs {
			fmt.Fprintf(&sb, "- `%s` (required=%t)\n", out.URI, out.Required)
		}
	}

	if len(b.Upstream) > 0 {
		sb.WriteString("\n## Upstream Summaries\n")
		for _, u := range b.Upstream {
			fmt.Fprintf(&sb, "- `%s` (%s): `%s` sha256=`%s`", u.TaskID, u.Title, u.LogicalURI, u.SHA256)
			if u.Summary != "" {
				fmt.Fprintf(&sb, " — %s", u.Summary)
			}
			sb.WriteString("\n")
		}
	}

	if len(b.VerifyCommand) > 0 {
		fmt.Fprintf(&sb, "\n## Verification Command\n`%s`\n", strings.Join(b.VerifyCommand, " "))
	}

	sb.WriteString("\n## Sub-Agent Panel Coordination\n")
	sb.WriteString("- Run `cohere-hc --skill` for the full guide to spawning and coordinating sub-agent panels on this node or other `herdr-core` nodes.\n")
	sb.WriteString("- Inspect online hosts/panels with `cohere-hc host ls` and `cohere-hc panel ls`; delegate with `cohere-hc panel call` (auto-replies back to `$HC_TERMINAL_ID`) and wait with `cohere-hc panel wait <call_id>`.\n")
	sb.WriteString("- Never use `--force` to bypass a `blocked` permission prompt, and never send restricted file contents to unauthorized hosts.\n")
	return sb.String()
}
