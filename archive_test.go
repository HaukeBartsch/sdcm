package main

import (
	"archive/zip"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
)

// tagsOf parses the placeholders of a template like main does.
func tagsOf(t *testing.T, template string) []TagReplacementTupel {
	t.Helper()
	var tags []TagReplacementTupel
	for _, m := range strings.FieldsFunc(template, func(r rune) bool { return r == '}' }) {
		i := strings.LastIndex(m, "{")
		if i < 0 || m[i:] == "{counter" {
			continue
		}
		tu, err := parsePlaceholder(m[i:] + "}")
		if err != nil {
			t.Fatalf("parsePlaceholder(%s}): %v", m[i:], err)
		}
		tags = append(tags, tu)
	}
	return tags
}

func TestFindArchiveFolder(t *testing.T) {
	cases := []struct {
		template string
		level    int
		folder   string
		wantErr  bool
	}{
		{"ProjectX/sub-{PatientID}/ses-{StudyDate}.zip/{SeriesNumber}_{SeriesDescription}_{PixelSpacing[0]}/{Modality==^MR$}_{counter}.dcm", 2, "ses-{StudyDate}.zip", false},
		{"{PatientID}/{StudyDate}.tar.gz/{counter}.dcm", 1, "{StudyDate}.tar.gz", false},
		{"{PatientID}/{StudyDate}.TGZ/{counter}.dcm", 1, "{StudyDate}.TGZ", false},
		{"data.tar/{counter}.dcm", 0, "data.tar", false},
		{"{PatientID}/x.tbz2/{counter}.dcm", 1, "x.tbz2", false},
		// the file name is never an archive
		{"{PatientID}/{counter}.zip", -1, "", false},
		// a placeholder at the end of the folder: a tag value "x.zip" must not create an archive
		{"{PatientID}/{SeriesDescription}/{counter}.dcm", -1, "", false},
		{"{PatientID}/a.zip{SeriesNumber}/{counter}.dcm", -1, "", false},
		// a '/' inside a filter does not start a new folder
		{"{SeriesDescription==a/b.zip}/{PatientID}.zip/{counter}.dcm", 1, "{PatientID}.zip", false},
		{"{SeriesDescription==a.zip/b}/{counter}.dcm", -1, "", false},
		// only one archive folder
		{"a.zip/b.tar/{counter}.dcm", -1, "", true},
	}
	for _, c := range cases {
		level, folder, err := findArchiveFolder(c.template, tagsOf(t, c.template))
		if (err != nil) != c.wantErr || level != c.level || folder != c.folder {
			t.Errorf("findArchiveFolder(%q) = %d, %q, %v; want %d, %q, error %v", c.template, level, folder, err, c.level, c.folder, c.wantErr)
		}
	}
}

func TestSplitArchivePath(t *testing.T) {
	cases := []struct {
		path     string
		pieces   []string
		replaced int
	}{
		{"ProjectX/sub-1/ses-2.zip", []string{"ProjectX", "sub-1", "ses-2.zip"}, 0},
		{"sub-1/.zip", []string{"sub-1", "___.zip"}, 1},
		{"sub-1/.tar.gz", []string{"sub-1", "___.tar.gz"}, 1},
		{"/.tgz", []string{"___", "___.tgz"}, 2},
		{"a/b.tar.bz2", []string{"a", "b.tar"}, 0},
		{"a/b.TBZ2", []string{"a", "b.tar"}, 0},
		{"a/.tar.bz2", []string{"a", "___.tar"}, 1},
	}
	for _, c := range cases {
		pieces, replaced := splitArchivePath(c.path)
		if !reflect.DeepEqual(pieces, c.pieces) || replaced != c.replaced {
			t.Errorf("splitArchivePath(%q) = %v, %d; want %v, %d", c.path, pieces, replaced, c.pieces, c.replaced)
		}
	}
}

func TestArchiveEntryName(t *testing.T) {
	if n, err := archiveEntryName([]string{"a", "b", "c.dcm"}); err != nil || n != "a/b/c.dcm" {
		t.Errorf("got %q, %v", n, err)
	}
	if n, err := archiveEntryName([]string{"a", "..", "c.dcm"}); err != nil || n != "c.dcm" {
		t.Errorf("got %q, %v", n, err)
	}
	for _, p := range [][]string{{"..", "c.dcm"}, {"a", "..", "..", "c.dcm"}, {".."}} {
		if n, err := archiveEntryName(p); err == nil {
			t.Errorf("archiveEntryName(%v) = %q, want an error", p, n)
		}
	}
}

func TestUniqueEntryName(t *testing.T) {
	names := map[string]struct{}{}
	got := []string{
		uniqueEntryName(names, "a/b.dcm"),
		uniqueEntryName(names, "a/b.dcm"),
		uniqueEntryName(names, "a/b.dcm"),
		uniqueEntryName(names, "c"),
		uniqueEntryName(names, "c"),
	}
	want := []string{"a/b.dcm", "a/b_001.dcm", "a/b_002.dcm", "c", "c_001"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

// A registry that can keep only one archive open has to close and reopen archives,
// no entry may be lost.
func TestRegistryReopen(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.dcm")
	if err := os.WriteFile(src, []byte("DICM data"), 0644); err != nil {
		t.Fatal(err)
	}
	for _, ext := range []string{".zip", ".tar", ".tar.gz"} {
		r := newArchiveRegistry(1)
		paths := []string{filepath.Join(dir, "a"+ext), filepath.Join(dir, "b"+ext), filepath.Join(dir, "c"+ext)}
		var wg sync.WaitGroup
		for w := 0; w < 8; w++ {
			wg.Add(1)
			go func(w int) {
				defer wg.Done()
				for i := 0; i < 30; i++ {
					if _, err := r.Write(paths[(w+i)%3], "s/x.dcm", src); err != nil {
						t.Error(err)
					}
				}
			}(w)
		}
		wg.Wait()
		r.CloseAll()
		total := 0
		for _, p := range paths {
			names := map[string]struct{}{}
			w, err := openArchiveWriter(p, names) // reads the existing entries
			if err != nil {
				t.Fatalf("%s: %v", p, err)
			}
			w.Close()
			total += len(names)
		}
		if total != 8*30 {
			t.Errorf("%s: %d entries, want %d", ext, total, 8*30)
		}
	}
}

func TestZipStored(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.dcm")
	if err := os.WriteFile(src, []byte(strings.Repeat("compressible ", 1000)), 0644); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "out.zip")
	r := newArchiveRegistry(4)
	if _, err := r.Write(p, "a/b.dcm", src); err != nil {
		t.Fatal(err)
	}
	r.CloseAll()
	z, err := zip.OpenReader(p)
	if err != nil {
		t.Fatal(err)
	}
	defer z.Close()
	if len(z.File) != 1 || z.File[0].Method != zip.Store || z.File[0].Name != "a/b.dcm" {
		t.Errorf("unexpected entries: %+v", z.File[0].FileHeader)
	}
}
