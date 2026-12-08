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
            "enum": ["critical", "high", "medium", "low"]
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
)
