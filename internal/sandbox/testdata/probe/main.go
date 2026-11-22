// Command probe reports what the sandbox shows at some paths. The sandbox
// tests build it statically and run it in a root filesystem that holds
// little else, so it cannot rely on a shell.
//
// It prints one line for each argument:
//
//	PATH: dir ENTRY...
//	PATH: file "CONTENT"
//	PATH: symlink TARGET
//	PATH: absent
//
// An argument "create:PATH" instead tries to create an empty file and prints
// "PATH: created" or "PATH: not created".
package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
)

func main() {
	for _, arg := range os.Args[1:] {
		if path, ok := strings.CutPrefix(arg, "create:"); ok {
			fmt.Printf("%s: %s\n", path, create(path))
		} else {
			fmt.Printf("%s: %s\n", arg, describe(arg))
		}
	}
}

func create(path string) string {
	f, err := os.Create(path)
	if err != nil {
		return "not created"
	}
	f.Close()
	return "created"
}

func describe(path string) string {
	info, err := os.Lstat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "absent"
	case err != nil:
		return "error " + err.Error()
	case info.Mode()&fs.ModeSymlink != 0:
		target, err := os.Readlink(path)
		if err != nil {
			return "error " + err.Error()
		}
		return "symlink " + target
	case info.IsDir():
		entries, err := os.ReadDir(path)
		if err != nil {
			return "error " + err.Error()
		}
		names := []string{"dir"}
		for _, e := range entries {
			names = append(names, e.Name())
		}
		return strings.Join(names, " ")
	}
	content, err := os.ReadFile(path)
	if err != nil {
		return "error " + err.Error()
	}
	return fmt.Sprintf("file %q", content)
}
