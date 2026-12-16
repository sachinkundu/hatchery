package prompts

const (
	// BugReproVerdictSchema defines the structured JSON output schema for bug_reproducer.tmpl.
	BugReproVerdictSchema = `{
  "type": "object",
  "properties": {
    "status": {
      "type": "string",
      "enum": ["reproduced", "already_fixed", "cannot_reproduce"]
    },
    "summary": {
      "type": "string"
    },
    "root_cause": {
      "type": "string"
    },
    "repro_test_path": {
      "type": "string"
    },
    "repro_command": {
      "type": "string"
    },
    "failure_excerpt": {
      "type": "string"
    }
  },
  "required": ["status", "summary"]
}`

	// BugVerifyBatchSchema defines the structured JSON output schema for bug_verifier.tmpl.
	BugVerifyBatchSchema = `{
  "type": "object",
  "properties": {
    "results": {
      "type": "array",
      "items": {
        "type": "object",
        "properties": {
          "issue_id": {
            "type": "string"
          },
          "status": {
            "type": "string",
            "enum": ["verified", "failed"]
          },
          "summary": {
            "type": "string"
          },
          "evidence": {
            "type": "string"
          }
        },
        "required": ["issue_id", "status", "summary", "evidence"]
      }
    }
  },
  "required": ["results"]
}`

	// ExploratoryReportSchema defines the structured JSON output schema for exploratory_tester.tmpl.
	ExploratoryReportSchema = `{
  "type": "object",
  "properties": {
    "summary": {
      "type": "string"
    },
    "areas_tested": {
      "type": "array",
      "items": {
        "type": "string"
      }
    },
    "bugs": {
      "type": "array",
      "items": {
        "type": "object",
        "properties": {
          "title": {
            "type": "string"
          },
          "severity": {
            "type": "string",
            "enum": ["critical", "major", "minor", "trivial"]
          },
          "disposition": {
            "type": "string",
            "enum": ["auto_fix", "triage"]
          },
          "area": {
            "type": "string"
          },
          "repro_steps": {
            "type": "string"
          },
          "expected": {
            "type": "string"
          },
          "actual": {
            "type": "string"
          },
          "evidence": {
            "type": "string"
          },
          "suspected_files": {
            "type": "array",
            "items": {
              "type": "string"
            }
          }
        },
        "required": ["title", "severity", "area", "repro_steps", "expected", "actual", "evidence"]
      }
    }
  },
  "required": ["summary", "areas_tested", "bugs"]
}`

	// CompoundProposalSchema defines the structured JSON output schema for compounder.tmpl.
	CompoundProposalSchema = `{
  "type": "object",
  "properties": {
    "summary": {
      "type": "string"
    },
    "target_layer": {
      "type": "string",
      "enum": ["script_or_lint", "skill", "repo_instructions", "prompt_template", "none"]
    },
    "changed_files": {
      "type": "array",
      "items": {
        "type": "string"
      }
    },
    "regression_task_id": {
      "type": "string"
    },
    "rationale": {
      "type": "string"
    },
    "reply": {
      "type": "string"
    },
    "comment_replies": {
      "type": "array",
      "items": {
        "type": "object",
        "properties": {
          "comment_id": { "type": "integer" },
          "status": {
            "type": "string",
            "enum": ["fixed", "wont_fix", "acknowledged"]
          },
          "body": { "type": "string" }
        },
        "required": ["comment_id", "status", "body"]
      }
    }
  },
  "required": ["summary", "target_layer", "changed_files", "rationale"]
}`

	// FeedbackTriageVerdictSchema defines the structured JSON output schema for feedback_triager.tmpl.
	FeedbackTriageVerdictSchema = `{
  "type": "object",
  "properties": {
    "disposition": {
      "type": "string",
      "enum": ["new_bug", "new_feature", "new_improvement", "duplicate", "already_fixed", "non_actionable"]
    },
    "category": {
      "type": "string",
      "enum": ["bug", "feature", "improvement"]
    },
    "matched_issue_id": {
      "type": "string"
    },
    "title": {
      "type": "string"
    },
    "severity": {
      "type": "string",
      "enum": ["critical", "high", "medium", "low"]
    },
    "summary": {
      "type": "string"
    },
    "visual_findings": {
      "type": "string"
    },
    "crash_analysis": {
      "type": "string"
    },
    "repro_steps": {
      "type": "string"
    },
    "expected": {
      "type": "string"
    },
    "actual": {
      "type": "string"
    },
    "user_problem": {
      "type": "string"
    },
    "evidence": {
      "type": "string"
    },
    "suspected_files": {
      "type": "array",
      "items": {
        "type": "string"
      }
    },
    "fixed_in_ref": {
      "type": "string"
    },
    "recommended_demo_mode": {
      "type": "string",
      "enum": ["none", "snapshot", "motion"]
    },
    "recommended_demo_reason": {
      "type": "string"
    }
  },
  "required": ["disposition", "severity", "summary"]
}`

	// FastTrackDemoPlanSchema defines the structured JSON output schema for fast-track plan-demo.
	FastTrackDemoPlanSchema = `{
  "type": "object",
  "properties": {
    "demo_mode": {
      "type": "string",
      "enum": ["none", "snapshot", "motion"]
    },
    "reason": {
      "type": "string"
    },
    "demo_plan": {
      "type": "string"
    }
  },
  "required": ["demo_mode", "reason"]
}`

	// EpicPlanSchema defines the structured JSON output schema for epic_planner.tmpl.
	EpicPlanSchema = `{
  "type": "object",
  "properties": {
    "summary": {
      "type": "string"
    },
    "edges": {
      "type": "array",
      "items": {
        "type": "object",
        "properties": {
          "from": {
            "type": "string"
          },
          "to": {
            "type": "string"
          },
          "kind": {
            "type": "string",
            "enum": ["logical", "file_collision", "bug_after_feature"]
          },
          "reason": {
            "type": "string"
          }
        },
        "required": ["from", "to", "kind", "reason"]
      }
    },
    "leaves": {
      "type": "array",
      "items": {
        "type": "object",
        "properties": {
          "issue_id": {
            "type": "string"
          },
          "mode": {
            "type": "string",
            "enum": ["dev_flow", "bug_verify_after_features", "bug_flow", "manual_ops", "skip_done"]
          },
          "scope_boundary": {
            "type": "string"
          }
        },
        "required": ["issue_id", "mode", "scope_boundary"]
      }
    }
  },
  "required": ["summary", "edges", "leaves"]
}`
)
