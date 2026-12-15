# hatchery-cd — Socket-Activated Staging & Prod CD Daemon

Listens on `/run/hatchery-cd.sock` to sync Forgejo `main`, deploy Staging (`hatchery-staging.service` + `hatchery-ui`), check drain safe points, and promote Production.

## Contents
- main.go / server.go / safepoint.go / promote.go
