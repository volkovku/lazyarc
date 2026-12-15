package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"
	"time"
)

func TestBranchesSeparateLocalAndRemoteRefs(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the Arc fixture uses a shell script")
	}
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	fakeArc := `#!/bin/sh
test "$*" = "branch --all -vv --json" || exit 1
printf '%s\n' '[
  {"name":"undated","local":true,"commit":{"date":""}},
  {"name":"older","local":true,"commit":{"date":"2026-12-15T12:00:00+03:00"}},
  {"name":"arcadia/trunk"},
  {"name":"trunk","local":true,"current":true,"remote":"arcadia/trunk","commit":{"date":"2026-12-13T10:00:00Z"}},
  {"name":"users/example/main","local":true,"commit":{"date":"2026-12-15T10:00:00Z"}},
  {"name":"arcadia/users/example/main"}
]'
`
	if err := os.WriteFile(filepath.Join(dir, "arc"), []byte(fakeArc), 0700); err != nil {
		t.Fatal(err)
	}

	local, remote, err := (repository{dir: dir}).branches(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	wantLocal := []entry{
		{id: "trunk", label: "trunk", current: true, upstream: "arcadia/trunk", commitDate: time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)},
		{id: "users/example/main", label: "users/example/main", commitDate: time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)},
		{id: "older", label: "older", commitDate: time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)},
		{id: "undated", label: "undated"},
	}
	wantRemote := []entry{
		{id: "arcadia/trunk", label: "arcadia/trunk"},
		{id: "arcadia/users/example/main", label: "arcadia/users/example/main"},
	}
	for i := range local {
		local[i].commitDate = local[i].commitDate.UTC()
	}
	if !reflect.DeepEqual(local, wantLocal) || !reflect.DeepEqual(remote, wantRemote) {
		t.Fatalf("local = %+v, remote = %+v", local, remote)
	}
}

func TestStatusEntriesKeepBothSidesOfPartiallyStagedFile(t *testing.T) {
	var result statusResult
	const response = `{
	  "status": {
	    "staged": [{"status":"modified", "path":"file with spaces"}],
	    "changed": [{"status":"modified", "path":"file with spaces"}],
	    "untracked": [{"status":"untracked", "path":"-new"}]
	  }
	}`
	if err := json.Unmarshal([]byte(response), &result); err != nil {
		t.Fatal(err)
	}
	want := []entry{
		{id: "-new", label: "-new", changed: "?", untracked: true},
		{id: "file with spaces", label: "file with spaces", staged: "M", changed: "M"},
	}
	if got := result.entries(); !reflect.DeepEqual(got, want) {
		t.Fatalf("entries = %+v, want %+v", got, want)
	}
}
