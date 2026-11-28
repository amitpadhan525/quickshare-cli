package main

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestSplitInputPaths(t *testing.T) {
	home, _ := os.UserHomeDir()
	got := splitInputPaths(`"/tmp/my photo.jpg" '~/docs/a.pdf' plain.txt 'file:///tmp/hello%20world.txt'`)
	want := []string{
		"/tmp/my photo.jpg",
		filepath.Join(home, "docs/a.pdf"),
		"plain.txt",
		"/tmp/hello world.txt",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("splitInputPaths = %#v, want %#v", got, want)
	}
}

func TestNormalizeDeviceName(t *testing.T) {
	cases := [][2]string{
		{"Biswajit S23", "biswajits23"},
		{"moto g54 5G", "motog545g"},
		{"Pixel-8 (Pro)", "pixel8pro"},
	}
	for _, tc := range cases {
		if got := normalizeDeviceName(tc[0]); got != tc[1] {
			t.Fatalf("normalizeDeviceName(%q) = %q, want %q", tc[0], got, tc[1])
		}
	}
}
