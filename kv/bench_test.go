package kv

import "testing"

func BenchmarkPut(b *testing.B) {
	db, _ := openFiles(b, b.TempDir())
	value := make([]byte, 700<<10)
	b.SetBytes(int64(len(value)))
	b.ReportAllocs()
	for b.Loop() {
		if err := db.Put("key", value); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkCompact(b *testing.B) {
	db, _ := openFiles(b, b.TempDir())
	for i := range 100 {
		if err := db.Put(string(rune('a'+i)), make([]byte, 100<<10)); err != nil {
			b.Fatal(err)
		}
	}
	b.SetBytes(100 * 100 << 10)
	b.ReportAllocs()
	for b.Loop() {
		if err := db.Compact(); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkOpen(b *testing.B) {
	dir := b.TempDir()
	db, _ := openFiles(b, dir)
	for i := range 100 {
		if err := db.Put(string(rune('a'+i)), make([]byte, 100<<10)); err != nil {
			b.Fatal(err)
		}
	}
	b.SetBytes(100 * 100 << 10)
	b.ReportAllocs()
	for b.Loop() {
		openFiles(b, dir)
	}
}
