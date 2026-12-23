// Command release-smoke 验证下载资产的 NDJSON 身份与终态。
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"time"
)

func main() {
	if len(os.Args) != 3 && len(os.Args) != 4 && len(os.Args) != 5 {
		panic("expected binary, version, and optional release source commit and build date")
	}
	expectedCommit := ""
	if len(os.Args) >= 4 {
		expectedCommit = os.Args[3]
		if !regexp.MustCompile(`^[0-9a-f]{40}$`).MatchString(expectedCommit) {
			panic("invalid release source commit")
		}
	}
	root, err := os.MkdirTemp("", "runtime-smoke-")
	check(err)
	defer os.RemoveAll(root)
	commands := [][]string{
		{"version", "--output", "ndjson"},
		{"doctor", "--offline", "--output", "ndjson", "--app-root", root},
	}
	for _, args := range commands {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		cmd := exec.CommandContext(ctx, os.Args[1], args...)
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		err := cmd.Run()
		cancel()
		if err != nil {
			panic(fmt.Sprintf("%v: %v: %s", args, err, stderr.String()))
		}
		lines := bytes.Split(bytes.TrimSuffix(stdout.Bytes(), []byte("\n")), []byte("\n"))
		terminal := 0
		for i, line := range lines {
			var event struct {
				Type           string `json:"type"`
				Sequence       int    `json:"sequence"`
				RuntimeVersion string `json:"runtimeVersion"`
				Success        bool   `json:"success"`
				Details        struct {
					Commit    string `json:"commit"`
					BuildDate string `json:"buildDate"`
				} `json:"details"`
			}
			check(json.Unmarshal(line, &event))
			if event.Sequence != i+1 {
				panic("invalid sequence")
			}
			if i == 0 && (event.Type != "hello" || event.RuntimeVersion != os.Args[2]) {
				panic("invalid hello")
			}
			if event.Type == "result" {
				terminal++
				if args[0] == "version" && len(os.Args) == 5 && event.Details.BuildDate != os.Args[4] {
					panic(fmt.Sprintf("version result build date = %q, want %q", event.Details.BuildDate, os.Args[4]))
				}
				if i != len(lines)-1 || !event.Success {
					panic("invalid terminal result")
				}
				if args[0] == "version" && expectedCommit != "" && event.Details.Commit != expectedCommit {
					panic(fmt.Sprintf("version result commit = %q, want %q", event.Details.Commit, expectedCommit))
				}
			}
		}
		if terminal != 1 {
			panic("missing or duplicate terminal result")
		}
	}
	entries, err := os.ReadDir(root)
	check(err)
	if len(entries) != 0 {
		panic(fmt.Sprintf("read-only smoke changed the app root: %v", entries))
	}
}
func check(err error) {
	if err != nil {
		panic(err)
	}
}
