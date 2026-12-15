# trajectory — Agent Stream Parser, Redactor & ATIF Converter

## Purpose
Parses `agy` and `opencode` NDJSON streams, scrubs credentials/secrets (`sanitize.go`), summarizes actions (`DescribeStageAction`), and writes Harbor `ATIF-v1.6` files.

## Key Files & Symbols
- action.go / atif.go / opencode.go / parser.go / sanitize.go / stream.go / summary.go

## Boundaries & Invariants
- Every persisted ATIF file and exported span attribute must pass secret redaction.
