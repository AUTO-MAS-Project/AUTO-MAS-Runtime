// linuxgate 验证 go test -json 记录中指定集成用例的终态。
package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strconv"
)

func main() {
	if len(os.Args) < 4 {
		fmt.Fprintln(os.Stderr, "usage: linuxgate log exit-status package:test ...")
		os.Exit(2)
	}
	path := os.Args[1]
	status, err := strconv.Atoi(os.Args[2])
	if err == nil {
		err = checkTestLog(path, status, os.Args[3:])
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "integration gate: %v; log: %s\n", err, path)
		os.Exit(1)
	}
}

func checkTestLog(path string, status int, required []string) (returnErr error) {
	log, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() {
		if err := log.Close(); returnErr == nil {
			returnErr = err
		}
	}()
	return requirePasses(log, status, required)
}

func requirePasses(log io.Reader, status int, required []string) error {
	if status != 0 {
		return fmt.Errorf("go test exited %d", status)
	}
	terminals := make(map[string]string, len(required))
	scanner := bufio.NewScanner(log)
	scanner.Buffer(make([]byte, 4096), 8<<20)
	for scanner.Scan() {
		var event struct {
			Action, Package, Test string
		}
		if err := json.Unmarshal(scanner.Bytes(), &event); err != nil {
			return fmt.Errorf("decode go test event: %w", err)
		}
		if event.Test == "" {
			continue
		}
		switch event.Action {
		case "pass", "fail", "skip":
			terminals[event.Package+":"+event.Test] = event.Action
		}
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("read go test events: %w", err)
	}
	for _, test := range required {
		if terminal := terminals[test]; terminal != "pass" {
			if terminal == "" {
				terminal = "missing"
			}
			return fmt.Errorf("expected pass for %s, got %s", test, terminal)
		}
	}
	return nil
}
