package models

import (
	"bytes"
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"

	"github.com/alexchwong/ai-trial-lab/internal/store"
)

// writeGGUF writes a minimal valid GGUF v3 header with metadata.
func writeGGUF(t *testing.T, path string) {
	var b bytes.Buffer
	b.WriteString("GGUF")
	le := binary.LittleEndian
	binary.Write(&b, le, uint32(3))
	binary.Write(&b, le, uint64(0)) // tensors
	binary.Write(&b, le, uint64(4)) // kv count
	str := func(s string) { binary.Write(&b, le, uint64(len(s))); b.WriteString(s) }
	str("general.architecture")
	binary.Write(&b, le, uint32(8))
	str("llama")
	str("general.file_type")
	binary.Write(&b, le, uint32(4))
	binary.Write(&b, le, uint32(15))
	str("llama.context_length")
	binary.Write(&b, le, uint32(4))
	binary.Write(&b, le, uint32(4096))
	str("tokenizer.ggml.tokens")
	binary.Write(&b, le, uint32(9))
	binary.Write(&b, le, uint32(8))
	binary.Write(&b, le, uint64(2))
	str("a")
	str("b")
	if err := os.WriteFile(path, b.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestGGUFAndInventory(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "orig", "m.gguf")
	os.MkdirAll(filepath.Dir(src), 0o755)
	writeGGUF(t, src)
	in, err := ReadGGUF(src)
	if err != nil || in.Architecture != "llama" || in.Quantisation != "Q4_K_M" || in.ContextLen != 4096 {
		t.Fatal(in, err)
	}
	s, _ := store.Open(filepath.Join(dir, "db"))
	defer s.Close()
	inv := &Inventory{S: s, ManagedDir: filepath.Join(dir, "managed")}
	e, err := inv.Import(context.Background(), src, ImportOptions{})
	if err != nil || !e.External || e.Path != src {
		t.Fatal(e, err)
	}
	again, _ := inv.Import(context.Background(), src, ImportOptions{Copy: true})
	if again.Path != src {
		t.Fatal("duplicate import made a second copy")
	}
	_ = inv.Reference(e.Digest, "app", "runtime")
	if _, err := inv.RemoveUnreferenced(e.Digest); err == nil {
		t.Fatal("referenced model removed")
	}
	_ = inv.Unreference("app")
	deleted, err := inv.RemoveUnreferenced(e.Digest)
	if err != nil || deleted {
		t.Fatal("external original deleted", err)
	}
	if _, err := os.Stat(src); err != nil {
		t.Fatal("external original gone")
	}
	c, err := inv.Import(context.Background(), src, ImportOptions{Copy: true})
	if err != nil || c.External || filepath.Dir(c.Path) != inv.ManagedDir {
		t.Fatal(c, err)
	}
	deleted, _ = inv.RemoveUnreferenced(c.Digest)
	if !deleted {
		t.Fatal("managed copy not deleted")
	}
	if _, err := ReadGGUF(filepath.Join(dir, "db")); err == nil {
		t.Fatal("non-GGUF accepted")
	}
}

func TestNeedsCopy(t *testing.T) {
	if !NeedsCopy("/mnt/c/Users/x/m.gguf", true) || NeedsCopy("/home/x/m.gguf", true) || NeedsCopy("/mnt/c/x", false) {
		t.Fatal("NeedsCopy wrong")
	}
}
