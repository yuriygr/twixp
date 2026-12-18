package singleinstance

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestObjectNamesFormat(t *testing.T) {
	m, e := objectNames(filepath.Join(os.TempDir(), "TwiXP"))
	if !strings.HasPrefix(m, `Local\TwiXP-`) || e != m+"-show" {
		t.Fatalf("имена %q, %q", m, e)
	}
}

func TestObjectNamesCaseInsensitive(t *testing.T) {
	a, _ := objectNames(filepath.Join(os.TempDir(), "Data"))
	b, _ := objectNames(filepath.Join(os.TempDir(), "data"))
	if a != b {
		t.Fatal("регистр пути не должен влиять на имя")
	}
}

func TestObjectNamesRelativePath(t *testing.T) {
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}

	rel, _ := objectNames("./data")
	abs, _ := objectNames(filepath.Join(wd, "data"))
	plain, _ := objectNames("data")
	if rel != abs || plain != abs {
		t.Fatal("относительный путь должен давать то же имя, что и абсолютный")
	}

	other := t.TempDir()
	if err := os.Chdir(other); err != nil {
		t.Fatal(err)
	}
	defer os.Chdir(wd)
	elsewhere, _ := objectNames("./data")
	if elsewhere == rel {
		t.Fatal("./data из другого рабочего каталога — другие данные, имя должно отличаться")
	}
}
