package main

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestSplitInputPaths(t *testing.T) {
	home, _ := os.UserHomeDir()
	got := splitInputPaths(`"/tmp/my photo.jpg" '~/docs/a.pdf' plain.txt`)
	want := []string{
		"/tmp/my photo.jpg",
		filepath.Join(home, "docs/a.pdf"),
		"plain.txt",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("splitInputPaths = %#v, want %#v", got, want)
	}
}
