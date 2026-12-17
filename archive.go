package main

// Archive output: writers for zip and tar archives, and a registry that keeps
// track of all archives written in one run.
//
// There are two ways to write into archives:
//   - the output argument is an archive (sdcm in out.zip), every file goes into it
//   - a folder of the -folder template ends with an archive extension
//     ("ses-{StudyDate}.zip/{SeriesNumber}/{counter}.dcm"), every file goes into
//     the archive that its path leads to, there can be many of those archives
//
// Both use the same registry. Archives are opened when the first file is written
// to them and stay open until the end of the run, unless too many are open at
// the same time. In that case the least recently used archive is closed, and
// reopened later if more files arrive for it.

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"container/list"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// archives is the registry of all archives written in this run.
var archives = newArchiveRegistry(defaultMaxOpenArchives)

// archiveLevel is the index of the archive folder in the -folder template
// ("a/b.zip/c/d.dcm" has the archive folder at index 1), -1 if there is none.
var archiveLevel = -1

// defaultMaxOpenArchives limits the number of archives that are open at the same time.
// An open tar.gz writer holds several hundred KB of compression state.
const defaultMaxOpenArchives = 256

// errArchiveUnusable is returned for files of an archive that could not be opened.
// The reason is printed once, when opening fails.
var errArchiveUnusable = errors.New("archive could not be opened")

// archiveSuffix returns the archive extension at the end of name as it is written
// (".zip", ".tar.gz", ".TGZ", ...), "" if name does not end in an archive extension.
func archiveSuffix(name string) string {
	lower := strings.ToLower(name)
	for _, s := range []string{".tar.bz2", ".tar.gz", ".tbz2", ".tgz", ".zip", ".tar"} {
		if strings.HasSuffix(lower, s) {
			return name[len(name)-len(s):]
		}
	}
	return ""
}

// withoutBzip2 changes a .tar.bz2 or .tbz2 name to .tar. Go cannot write bzip2,
// such archives are written as uncompressed tar files. The second return value
// is true if the name was changed.
func withoutBzip2(name string) (string, bool) {
	lower := strings.ToLower(name)
	switch {
	case strings.HasSuffix(lower, ".tar.bz2"):
		return name[:len(name)-len(".bz2")], true
	case strings.HasSuffix(lower, ".tbz2"):
		return name[:len(name)-len(".tbz2")] + ".tar", true
	}
	return name, false
}

// findArchiveFolder returns the index of the folder in the template that ends with
// an archive extension, and that folder as written in the template. It returns -1
// if there is no such folder. Only the literal text of the template counts, a tag
// value like "x.zip" does not create an archive. The file name (last element) is
// never an archive. More than one archive folder is an error.
func findArchiveFolder(template string, tags []TagReplacementTupel) (int, string, error) {
	folders := templateFolders(template, tags)
	level := -1
	for i, folder := range folders[:len(folders)-1] {
		// only literal text counts, remove the placeholders
		literal := folder
		for _, tu := range tags {
			literal = strings.ReplaceAll(literal, tu.Value, "\x00")
		}
		literal = strings.ReplaceAll(literal, "{counter}", "\x00")
		if archiveSuffix(literal) == "" {
			continue
		}
		if level >= 0 {
			return -1, "", fmt.Errorf("the -folder/-format path \"%s\" contains more than one archive folder (\"%s\" and \"%s\"), only one is allowed",
				template, folders[level], folder)
		}
		level = i
	}
	if level < 0 {
		return -1, "", nil
	}
	return level, folders[level], nil
}

// templateFolders splits the template at each '/' that is not part of a placeholder,
// a filter like {SeriesDescription==a/b} does not start a new folder. This gives
// the same folders as splitting the path after the placeholders are replaced,
// because tag values cannot contain a '/' (sanitizeFilenameReplacer). The last
// element is the file name.
func templateFolders(template string, tags []TagReplacementTupel) []string {
	known := map[string]bool{"{counter}": true}
	for _, tu := range tags {
		known[tu.Value] = true
	}
	placeholder := regexp.MustCompile(`^{[^{}]*}`)
	var folders []string
	start := 0
	for i := 0; i < len(template); i++ {
		if template[i] == '{' {
			if m := placeholder.FindString(template[i:]); known[m] {
				i += len(m) - 1
				continue
			}
		}
		if template[i] == '/' {
			folders = append(folders, template[start:i])
			start = i + 1
		}
	}
	return append(folders, template[start:])
}

// splitArchivePath splits the path up to and including the archive folder. The last
// element is the archive file name, an empty name keeps its extension ("___.tar.gz").
// A .tar.bz2 name becomes .tar (see withoutBzip2).
func splitArchivePath(p string) ([]string, int) {
	pieces, replaced := splitPath(p)
	name := pieces[len(pieces)-1]
	// splitPath only knows single extensions, ".tar.gz" would keep the name ".tar.gz"
	if suf := archiveSuffix(name); suf != "" && strings.TrimSuffix(name, suf) == "" {
		name = emptyFolderName + suf
		replaced++
	}
	pieces[len(pieces)-1], _ = withoutBzip2(name)
	return pieces, replaced
}

// archiveEntryName joins the path inside an archive. Entry names always use '/'.
// A name that would point outside of the archive ("../x.dcm", from a tag value "..")
// is an error.
func archiveEntryName(pieces []string) (string, error) {
	name := path.Join(pieces...)
	if name == ".." || strings.HasPrefix(name, "../") || path.IsAbs(name) {
		return "", fmt.Errorf("operation not allowed, archive entry \"%s\" would be outside of the archive", strings.Join(pieces, "/"))
	}
	return name, nil
}

// writeArchiveEntry writes in_file into archiveFile as entry pieces. With -method
// dirs_only only the folders of the entry are written.
func writeArchiveEntry(archiveFile string, pieces []string, in_file string) (int64, error) {
	name, err := archiveEntryName(pieces)
	if err != nil {
		exitGracefully(err)
	}
	if methodFlag == "dirs_only" {
		return 0, archives.WriteDirs(archiveFile, path.Dir(name))
	}
	return archives.Write(archiveFile, name, in_file)
}

// maxOpenArchives returns how many archives may be open at the same time. The
// environment variable SDCM_MAX_OPEN_ARCHIVES overrides it (used by the tests).
func maxOpenArchives(workers int) int {
	if s := os.Getenv("SDCM_MAX_OPEN_ARCHIVES"); s != "" {
		if n, err := strconv.Atoi(s); err == nil && n > 0 {
			return n
		}
	}
	n := defaultMaxOpenArchives
	// Go raises the soft limit of open files to the maximum at startup, use 80% of it
	// and keep room for the input and output files of the workers.
	if limit := openFileLimit(); limit > 0 {
		if avail := limit*8/10 - 4*workers - 32; avail < n {
			n = avail
		}
	}
	return max(n, 1)
}

// ---------------------------------------------------------------------------
// writers
// ---------------------------------------------------------------------------

// archiveWriter writes entries into one archive file. It is not safe for
// concurrent use, the registry writes one entry at a time.
type archiveWriter interface {
	// WriteFile adds the file src as entry name (e.g. "PatientID/StudyDate/...").
	WriteFile(name string, src string) (int64, error)
	// WriteDir adds a folder entry, name ends with '/'.
	WriteDir(name string) error
	// Close finalizes the archive.
	Close() error
}

// archiveFile is the file an archive is written to. If the archive existed
// already (an archive that was closed earlier in this run, or one from an earlier
// run with -brave) its entries are copied into a temporary file first, the
// temporary file replaces the archive when it is closed.
type archiveFile struct {
	f         *os.File
	tmpPath   string // "" if the archive is new
	finalPath string
}

// createArchiveFile creates the file for the archive path. It returns the open
// original archive (nil if there is none) for copying its entries.
func createArchiveFile(p string) (*archiveFile, *os.File, error) {
	info, err := os.Stat(p)
	if err == nil && info.IsDir() {
		return nil, nil, fmt.Errorf("%s is a directory", p)
	}
	if err == nil && info.Size() > 0 {
		old, err := os.Open(p)
		if err != nil {
			return nil, nil, err
		}
		tmp, err := os.CreateTemp(filepath.Dir(p), "."+filepath.Base(p)+".*.tmp")
		if err != nil {
			old.Close()
			return nil, nil, err
		}
		return &archiveFile{f: tmp, tmpPath: tmp.Name(), finalPath: p}, old, nil
	}
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0666)
	if err != nil {
		return nil, nil, err
	}
	return &archiveFile{f: f, finalPath: p}, nil, nil
}

// finish closes the file and moves a temporary file into place. err is the error
// of the archive writer, on any error the temporary file is removed and the
// original archive is kept.
func (a *archiveFile) finish(err error) error {
	if cerr := a.f.Close(); err == nil {
		err = cerr
	}
	if a.tmpPath != "" {
		if err == nil {
			err = os.Rename(a.tmpPath, a.finalPath)
		}
		if err != nil {
			os.Remove(a.tmpPath)
		}
	}
	return err
}

// discard removes a file that was created but could not be set up as an archive.
func (a *archiveFile) discard() {
	a.f.Close()
	if a.tmpPath != "" {
		os.Remove(a.tmpPath)
	} else {
		os.Remove(a.finalPath)
	}
}

// openArchiveWriter opens the archive at path p for writing. Entries of an existing
// archive are kept, their names are added to names.
func openArchiveWriter(p string, names map[string]struct{}) (archiveWriter, error) {
	typ := getArchiveType(p)
	if typ == "" || typ == "tar.bz2" {
		return nil, fmt.Errorf("unsupported archive type for output: %s", p)
	}
	af, old, err := createArchiveFile(p)
	if err != nil {
		return nil, err
	}
	var w archiveWriter
	if typ == "zip" {
		w, err = newZipArchiveWriter(af, old, names)
	} else {
		w, err = newTarArchiveWriter(af, typ == "tar.gz", old, names)
	}
	if old != nil {
		old.Close()
	}
	if err != nil {
		af.discard()
		return nil, err
	}
	return w, nil
}

// zipArchiveWriter writes a zip archive. Entries are stored without compression:
// DICOM files compress little and storing is about as fast as copying.
type zipArchiveWriter struct {
	af *archiveFile
	w  *zip.Writer
}

func newZipArchiveWriter(af *archiveFile, old *os.File, names map[string]struct{}) (*zipArchiveWriter, error) {
	z := &zipArchiveWriter{af: af, w: zip.NewWriter(af.f)}
	if old == nil {
		return z, nil
	}
	info, err := old.Stat()
	if err != nil {
		return nil, err
	}
	r, err := zip.NewReader(old, info.Size())
	if err != nil {
		return nil, fmt.Errorf("could not read existing archive %s: %w", af.finalPath, err)
	}
	for _, f := range r.File {
		if err := z.w.Copy(f); err != nil { // raw copy, compressed entries stay compressed
			return nil, fmt.Errorf("could not copy %s from existing archive %s: %w", f.Name, af.finalPath, err)
		}
		names[f.Name] = struct{}{}
	}
	return z, nil
}

func (z *zipArchiveWriter) WriteFile(name string, src string) (int64, error) {
	file, err := os.Open(src)
	if err != nil {
		return 0, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return 0, err
	}
	header := &zip.FileHeader{Name: name, Method: zip.Store, Modified: info.ModTime()}
	header.SetMode(info.Mode().Perm())
	w, err := z.w.CreateHeader(header)
	if err != nil {
		return 0, err
	}
	return io.Copy(w, file)
}

func (z *zipArchiveWriter) WriteDir(name string) error {
	header := &zip.FileHeader{Name: name, Method: zip.Store, Modified: time.Now()}
	header.SetMode(fs.ModeDir | 0755)
	_, err := z.w.CreateHeader(header)
	return err
}

func (z *zipArchiveWriter) Close() error {
	return z.af.finish(z.w.Close())
}

// tarArchiveWriter writes a tar archive, gzip compressed for .tar.gz and .tgz.
type tarArchiveWriter struct {
	af *archiveFile
	g  *gzip.Writer // nil for an uncompressed tar
	w  *tar.Writer
}

func newTarArchiveWriter(af *archiveFile, compress bool, old *os.File, names map[string]struct{}) (*tarArchiveWriter, error) {
	t := &tarArchiveWriter{af: af}
	var out io.Writer = af.f
	if compress {
		t.g = gzip.NewWriter(af.f)
		out = t.g
	}
	t.w = tar.NewWriter(out)
	if old == nil {
		return t, nil
	}
	var in io.Reader = old
	if compress {
		g, err := gzip.NewReader(old)
		if err != nil {
			return nil, fmt.Errorf("could not read existing archive %s: %w", af.finalPath, err)
		}
		defer g.Close()
		in = g
	}
	r := tar.NewReader(in)
	for {
		header, err := r.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("could not read existing archive %s: %w", af.finalPath, err)
		}
		if err := t.w.WriteHeader(header); err != nil {
			return nil, err
		}
		if _, err := io.Copy(t.w, r); err != nil {
			return nil, fmt.Errorf("could not copy %s from existing archive %s: %w", header.Name, af.finalPath, err)
		}
		names[header.Name] = struct{}{}
	}
	return t, nil
}

func (t *tarArchiveWriter) WriteFile(name string, src string) (int64, error) {
	file, err := os.Open(src)
	if err != nil {
		return 0, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return 0, err
	}
	header := &tar.Header{
		Typeflag: tar.TypeReg,
		Name:     name,
		Size:     info.Size(),
		Mode:     int64(info.Mode().Perm()),
		ModTime:  info.ModTime(),
	}
	if err := t.w.WriteHeader(header); err != nil {
		return 0, err
	}
	return io.Copy(t.w, file)
}

func (t *tarArchiveWriter) WriteDir(name string) error {
	return t.w.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: name, Mode: 0755, ModTime: time.Now()})
}

func (t *tarArchiveWriter) Close() error {
	err := t.w.Close()
	if t.g != nil {
		if gerr := t.g.Close(); err == nil {
			err = gerr
		}
	}
	return t.af.finish(err)
}

// ---------------------------------------------------------------------------
// registry
// ---------------------------------------------------------------------------

// archiveRegistry keeps track of all archives of a run. At most maxOpen archives
// are open at the same time.
type archiveRegistry struct {
	mu      sync.Mutex
	handles map[string]*archiveHandle // every archive of this run by its path, open or closed
	lru     *list.List                // open archives, the most recently used first
	maxOpen int
}

// archiveHandle is one archive. Its fields are guarded by the registry lock
// (inUse, elem) or by mu (w, names). err is set while holding both.
type archiveHandle struct {
	path  string
	mu    sync.Mutex // one entry is written at a time
	w     archiveWriter
	names map[string]struct{} // entry names in the archive, to make new names unique
	inUse int                 // workers that use the archive, it is not closed while > 0
	elem  *list.Element       // position in lru, nil while closed
	err   error               // the archive could not be opened, it is not tried again
}

func newArchiveRegistry(maxOpen int) *archiveRegistry {
	return &archiveRegistry{handles: map[string]*archiveHandle{}, lru: list.New(), maxOpen: max(maxOpen, 1)}
}

// acquire returns the handle for archive p and marks it as in use.
func (r *archiveRegistry) acquire(p string) (*archiveHandle, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	h := r.handles[p]
	if h == nil {
		h = &archiveHandle{path: p, names: map[string]struct{}{}}
		r.handles[p] = h
	}
	if h.err != nil {
		return nil, h.err
	}
	h.inUse++
	if h.elem != nil {
		r.lru.MoveToFront(h.elem)
		return h, nil
	}
	// the archive will be opened by the caller, make room for it
	for e := r.lru.Back(); e != nil && r.lru.Len() >= r.maxOpen; {
		prev := e.Prev()
		if old := e.Value.(*archiveHandle); old.inUse == 0 {
			r.closeLocked(old)
		}
		e = prev
	}
	h.elem = r.lru.PushFront(h)
	return h, nil
}

// release marks the handle as no longer used by the caller.
func (r *archiveRegistry) release(h *archiveHandle) {
	r.mu.Lock()
	h.inUse--
	r.mu.Unlock()
}

// closeLocked closes an archive that is not in use. The registry lock is held.
func (r *archiveRegistry) closeLocked(h *archiveHandle) {
	if h.w != nil {
		if err := h.w.Close(); err != nil {
			fmt.Fprintf(os.Stderr, "Error: could not finish archive %s: %v\n", h.path, err)
		}
		h.w = nil
	}
	r.lru.Remove(h.elem)
	h.elem = nil
}

// open opens the archive of a handle that is in use. h.mu is held.
func (r *archiveRegistry) open(h *archiveHandle) error {
	if h.w != nil {
		return nil
	}
	if h.err != nil { // another worker failed to open it while this one waited
		return h.err
	}
	w, err := openArchiveWriter(h.path, h.names)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: could not open archive %s, its files are skipped: %v\n", h.path, err)
		r.mu.Lock()
		h.err = fmt.Errorf("%w: %s", errArchiveUnusable, h.path)
		r.lru.Remove(h.elem)
		h.elem = nil
		r.mu.Unlock()
		return h.err
	}
	h.w = w
	return nil
}

// use runs fn with the open archive p, one call at a time for each archive.
func (r *archiveRegistry) use(p string, fn func(h *archiveHandle) error) error {
	h, err := r.acquire(p)
	if err != nil {
		return err
	}
	defer r.release(h)
	h.mu.Lock()
	defer h.mu.Unlock()
	if err := r.open(h); err != nil {
		return err
	}
	return fn(h)
}

// Write adds the file src to the archive p as entry name. If the name exists
// already a _001, _002 ... suffix is added, as for files in folders.
func (r *archiveRegistry) Write(p string, name string, src string) (int64, error) {
	var n int64
	err := r.use(p, func(h *archiveHandle) error {
		var err error
		n, err = h.w.WriteFile(uniqueEntryName(h.names, name), src)
		return err
	})
	return n, err
}

// WriteDirs adds folder entries for dir and its parents to archive p, folders that
// exist already are skipped. With dir "." the archive is only created.
func (r *archiveRegistry) WriteDirs(p string, dir string) error {
	return r.use(p, func(h *archiveHandle) error {
		if dir == "." || dir == "" {
			return nil
		}
		parts := strings.Split(dir, "/")
		for i := range parts {
			name := strings.Join(parts[:i+1], "/") + "/"
			if _, ok := h.names[name]; ok {
				continue
			}
			h.names[name] = struct{}{}
			if err := h.w.WriteDir(name); err != nil {
				return err
			}
		}
		return nil
	})
}

// Create makes sure archive p exists, even if no file is written to it.
func (r *archiveRegistry) Create(p string) error {
	return r.WriteDirs(p, ".")
}

// CloseAll finishes all open archives. Call it after all workers are done.
func (r *archiveRegistry) CloseAll() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for e := r.lru.Front(); e != nil; {
		next := e.Next()
		r.closeLocked(e.Value.(*archiveHandle))
		e = next
	}
}

// uniqueEntryName adds name to names and returns it. If it is taken it adds a
// _001, _002 ... suffix before the extension, like createUnique does for files.
func uniqueEntryName(names map[string]struct{}, name string) string {
	if _, ok := names[name]; !ok {
		names[name] = struct{}{}
		return name
	}
	dir, base := path.Split(name)
	ext := path.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	for c := 1; ; c++ {
		n := fmt.Sprintf("%s%s_%03d%s", dir, stem, c, ext)
		if _, ok := names[n]; !ok {
			names[n] = struct{}{}
			atomic.AddInt32(&renamedDuplicates, 1)
			if debugFlag {
				fmt.Fprintf(os.Stderr, "make archive entry name unique: \"%s\"\n\n", n)
			}
			return n
		}
	}
}
