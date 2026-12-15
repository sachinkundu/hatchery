# trajectory — Agent Stream Parser, Redactor & ATIF Converter

Parses `agy` and `opencode` NDJSON streams, scrubs credentials/secrets (`sanitize.go`), summarizes actions (`DescribeStageAction`), and writes Harbor `ATIF-v1.6` files.

## Contents
- action.go / atif.go / opencode.go / parser.go / sanitize.go / stream.go / summary.go
