<!-- hatchery:prompt_template=ci_fixer.tmpl -->
{
  "IssueID": "SAC-903",
  "Title": "Fix golangci-lint error and data race in metrics counter",
  "Branch": "feat/sac-903",
  "BaseBranch": "main",
  "HeadSHA": "HEAD",
  "ChangeID": "add-metrics",
  "ChangeDir": "openspec/changes/add-metrics",
  "Summary": "Forgejo CI quality stage failed on golangci-lint and go test -race",
  "FailingLogs": "=== golangci-lint run ./... ===\nmetrics.go:38:14: Error return value of `fmt.Fprintf` is not checked (errcheck)\n\tfmt.Fprintf(w, \"%s %d\\n\", k, c.counts[k])\n\t           ^\n\n=== go test -race ./... ===\n==================\nWARNING: DATA RACE\nWrite at 0x00c000120180 by goroutine 9:\n  example.com/metrics.(*Counter).Inc()\n      /workspace/metrics.go:21 +0x44\nPrevious read at 0x00c000120180 by goroutine 8:\n  example.com/metrics.(*Counter).Inc()\n      /workspace/metrics.go:21 +0x38\n==================\n--- FAIL: TestCounterConcurrent (0.01s)\nFAIL",
  "VerifyCommand": "make check"
}
