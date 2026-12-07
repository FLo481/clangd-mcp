package lsp

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestHeaderOverrideDirectAndUmbrella(t *testing.T) {
	dir := t.TempDir()
	srcDir := filepath.Join(dir, "SAPup")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}

	write := func(name, content string) string {
		p := filepath.Join(srcDir, name)
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}

	strH := write("SAPupLibString.h", "typedef SAP_UC T;\n")
	strC := write("SAPupLibString.c", "#include \"saptype.h\"\n#include \"SAPupLibBase.h\"\n#include \"SAPupLibString.h\"\nvoid f() {}\n")
	statusH := write("SAPupphstatus.h", "void status(SAP_UC *s);\n")
	umbrellaH := write("SAPupf.h", "#ifndef __SAPUPF_H__\n#define __SAPUPF_H__\n#include \"SAPupLibBase.h\"\n#include \"SAPupphstatus.h\"\n#endif\n")
	_ = umbrellaH
	statusC := write("SAPupphstatus.c", "#include \"sapincl.h\"\n#include \"SAPupf.h\"\nvoid status(SAP_UC *s) {}\n")

	cdbPath := filepath.Join(dir, "compile_commands.json")
	entries := []CompileEntry{
		{Directory: dir, File: strC, Arguments: []string{"clang++", "-xc++", "-I" + srcDir, "-c", "-o", "str.o", strC}},
		{Directory: dir, File: statusC, Arguments: []string{"clang++", "-xc++", "-I" + srcDir, "-c", "-o", "status.o", statusC}},
	}
	data, err := json.Marshal(entries)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cdbPath, data, 0o644); err != nil {
		t.Fatal(err)
	}

	db, err := LoadCompileDB(cdbPath)
	if err != nil {
		t.Fatal(err)
	}
	if db.Seed() != strC {
		t.Fatalf("Seed = %q, want %q", db.Seed(), strC)
	}

	// Direct includer: SAPupLibString.c -> SAPupLibString.h
	ov, ok := db.HeaderOverrideFor(strH)
	if !ok {
		t.Fatal("expected override for SAPupLibString.h")
	}
	if !strings.Contains(ov.Preamble, `#include "saptype.h"`) || !strings.Contains(ov.Preamble, `#include "SAPupLibBase.h"`) {
		t.Fatalf("unexpected direct preamble:\n%s", ov.Preamble)
	}
	if strings.Contains(ov.Preamble, "SAPupLibString.h") {
		t.Fatalf("preamble must not include target header:\n%s", ov.Preamble)
	}
	joined := strings.Join(ov.Args, " ")
	if !strings.Contains(joined, "-x c++-header") || strings.Contains(joined, "str.o") || strings.Contains(joined, strC) {
		t.Fatalf("unexpected header args: %v", ov.Args)
	}

	// Umbrella includer: SAPupphstatus.c -> SAPupf.h -> SAPupphstatus.h
	ov2, ok := db.HeaderOverrideFor(statusH)
	if !ok {
		t.Fatal("expected override for SAPupphstatus.h")
	}
	if !strings.Contains(ov2.Preamble, `#include "sapincl.h"`) ||
		!strings.Contains(ov2.Preamble, `#include "SAPupLibBase.h"`) ||
		!strings.Contains(ov2.Preamble, "#endif") {
		t.Fatalf("unexpected umbrella preamble:\n%s", ov2.Preamble)
	}
	if strings.Contains(ov2.Preamble, "SAPupphstatus.h") {
		t.Fatalf("umbrella preamble must not include target header:\n%s", ov2.Preamble)
	}
}

func TestCompileDBChangedOnDisk(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "main.cpp")
	if err := os.WriteFile(src, []byte("int main() { return 0; }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cdbPath := filepath.Join(dir, "compile_commands.json")
	writeCDB := func(extra string) {
		entries := []CompileEntry{{Directory: dir, File: src, Arguments: []string{"clang++", "-c", src, extra}}}
		data, err := json.Marshal(entries)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cdbPath, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	writeCDB("-DFIRST")
	db, err := LoadCompileDB(cdbPath)
	if err != nil {
		t.Fatal(err)
	}
	if db.Path() != cdbPath {
		t.Fatalf("Path() = %q, want %q", db.Path(), cdbPath)
	}
	if db.ChangedOnDisk() {
		t.Fatal("ChangedOnDisk() = true immediately after load")
	}

	writeCDB("-DSECOND_LONGER")
	future := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(cdbPath, future, future); err != nil {
		t.Fatal(err)
	}
	if !db.ChangedOnDisk() {
		t.Fatal("ChangedOnDisk() = false after modifying compile_commands.json")
	}
}
