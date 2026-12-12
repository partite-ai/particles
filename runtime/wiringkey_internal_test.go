package runtime

import (
	"bytes"
	"testing"
	"testing/fstest"
)

// A link is cached by wiringKey, so the key must change with anything
// particle-link reads: here, a custom section the manifest's hashes leave
// out (such as a component-type section, which the linker reads).
func TestWiringKey(t *testing.T) {
	manifest := []byte(`{"libraries": [{"file": "site-packages/a.so"}]}`)
	lib := []byte("\x00asm\x01\x00\x00\x00")
	particle := func(lib []byte) fstest.MapFS {
		return fstest.MapFS{"_deps/site-packages/a.so": &fstest.MapFile{Data: lib}}
	}
	engine := []byte("engine")

	key, err := wiringKey(engine, particle(lib), manifest)
	if err != nil {
		t.Fatal(err)
	}
	again, err := wiringKey(engine, particle(bytes.Clone(lib)), manifest)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(key, again) {
		t.Error("the same particle has two keys")
	}

	// A custom section named component-type:x, with no contents.
	custom := append(bytes.Clone(lib), 0, 17, 16)
	custom = append(custom, "component-type:x"...)
	other, err := wiringKey(engine, particle(custom), manifest)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(key, other) {
		t.Error("adding a custom section to a library doesn't change the key")
	}

	if _, err := wiringKey([]byte("other engine"), particle(lib), manifest); err != nil {
		t.Fatal(err)
	} else if k, _ := wiringKey([]byte("other engine"), particle(lib), manifest); bytes.Equal(k, key) {
		t.Error("another engine has the same key")
	}

	// No libraries: the key is the engine's alone.
	if _, err := wiringKey(engine, fstest.MapFS{}, nil); err != nil {
		t.Errorf("no manifest: %v", err)
	}

	// Library files must be the particle's own.
	for _, file := range []string{"/engine/libc.so", "../../engine/libc.so", "site-packages/missing.so"} {
		m := []byte(`{"libraries": [{"file": "` + file + `"}]}`)
		if _, err := wiringKey(engine, particle(lib), m); err == nil {
			t.Errorf("library file %q: no error", file)
		}
	}
}
