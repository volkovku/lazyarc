package main

import (
	"encoding/json"
	"reflect"
	"testing"
)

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
