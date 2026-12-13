// Code written 2024 by Hauke Bartsch.
// Use of this source code is governed by the GNU General Public License
// version 3 (GPLv3) that can be found in the LICENSE file.

package main

import (
	"bytes"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"flag"
	"sync/atomic"

	"github.com/iafan/cwalk"

	"github.com/suyashkumar/dicom"
	//"github.com/haukebartsch/dicom"
	//"github.com/haukebartsch/dicom/pkg/tag"

	"github.com/suyashkumar/dicom/pkg/tag"

	"golang.org/x/text/message"

	"github.com/djherbis/times"

	_ "net/http/pprof"

	"archive/tar"
	"archive/zip"
	"compress/bzip2"
	"compress/gzip"
)

const version string = "0.1.0"

// The string below will be replaced during build time using
// -ldflags "-X main.compileDate=`date -u +.%Y%m%d.%H%M%S"`"
var compileDate string = ".unknown"

//var own_name string = "sdcm"

var counter int32
var counterError int32
var archiveCounter int32 // counts files written to archive output
var bytesWritten int64
var ProcessDataPath string
var InputDataPath string
var startTime time.Time
var spinner_c int = 0
var spinner = []string{"⣾ ", "⣽ ", "⣻ ", "⢿ ", "⡿ ", "⣟ ", "⣯ ", "⣷ "}
var output string = ""                  // the output folder, variable is global so we can check if we are still inside
var archiveWriterInstance archiveWriter // archive writer for archive output (nil when not using archive output)

// TagReplacementTupel holds one parsed placeholder of the -folder template, for example
// "{PatientID}", "{PixelSpacing[0]}", "{ImageType[2]==AXIAL}" or "{0010,0020}".
type TagReplacementTupel struct {
	Key    tag.Tag        // the DICOM tag referenced by the placeholder
	Value  string         // the full placeholder text including the curly braces
	Index  int            // index into a multi-valued tag, -1 if no index was given
	Filter *regexp.Regexp // regular expression the value has to match, nil if no filter was given
}

// errUnknownTag is returned if a placeholder names a tag that is not in the DICOM dictionary
var errUnknownTag = errors.New("unknown DICOM tag")

// groupElementRegex matches tags given as group,element in hex, optionally in parentheses: 0010,0020 or (0010,0020)
var groupElementRegex = regexp.MustCompile(`^\(?([0-9A-Fa-f]{4}),([0-9A-Fa-f]{4})\)?$`)

// parseTagName resolves a DICOM tag given either by keyword (PatientID) or as group,element (0010,0020).
func parseTagName(name string) (tag.Tag, error) {
	if m := groupElementRegex.FindStringSubmatch(name); m != nil {
		g, _ := strconv.ParseUint(m[1], 16, 16)
		e, _ := strconv.ParseUint(m[2], 16, 16)
		return tag.Tag{Group: uint16(g), Element: uint16(e)}, nil
	}
	info, err := tag.FindByKeyword(name)
	if err != nil {
		return tag.Tag{}, fmt.Errorf("%w: %s", errUnknownTag, name)
	}
	return info.Tag, nil
}

// parsePlaceholder parses a placeholder like "{ImageType[2]==AXIAL}" into its parts.
// Syntax: {<tag>[<index>]==<regexp>} where <tag> is a keyword or group,element and
// both the index and the filter are optional.
func parsePlaceholder(placeholder string) (TagReplacementTupel, error) {
	tu := TagReplacementTupel{Value: placeholder, Index: -1}
	e := placeholder[1 : len(placeholder)-1]

	// split off a filter, '==' is documented, a single '=' is accepted as well
	name, filter, found := strings.Cut(e, "==")
	if !found {
		name, filter, found = strings.Cut(e, "=")
	}
	if found {
		re, err := regexp.Compile(filter)
		if err != nil {
			return tu, fmt.Errorf("invalid regular expression \"%s\" in %s (%s)", filter, placeholder, err)
		}
		tu.Filter = re
	}

	// split off an index
	if before, after, ok := strings.Cut(name, "["); ok {
		indexStr, rest, ok := strings.Cut(after, "]")
		if !ok || rest != "" {
			return tu, fmt.Errorf("invalid index notation in %s, expected <tag>[<index>]", placeholder)
		}
		index, err := strconv.Atoi(strings.TrimSpace(indexStr))
		if err != nil || index < 0 {
			return tu, fmt.Errorf("cannot convert index \"%s\" to a non-negative integer in %s", indexStr, placeholder)
		}
		tu.Index = index
		name = before
	}

	t, err := parseTagName(strings.TrimSpace(name))
	if err != nil {
		return tu, err
	}
	tu.Key = t
	return tu, nil
}

// valueToStrings converts a DICOM element value into a list of strings. Non-string values
// (integers, floats, raw bytes) are converted as well, sequences and pixel data return nil.
func valueToStrings(v dicom.Value) []string {
	switch v.ValueType() {
	case dicom.Strings:
		return dicom.MustGetStrings(v)
	case dicom.Ints:
		ints := dicom.MustGetInts(v)
		res := make([]string, len(ints))
		for i, n := range ints {
			res[i] = strconv.Itoa(n)
		}
		return res
	case dicom.Floats:
		floats := dicom.MustGetFloats(v)
		res := make([]string, len(floats))
		for i, f := range floats {
			res[i] = strconv.FormatFloat(f, 'g', -1, 64)
		}
		return res
	case dicom.Bytes:
		// e.g. private tags read with implicit VR, keep only printable characters
		s := strings.Map(func(r rune) rune {
			if r < 32 || r == 127 {
				return -1
			}
			return r
		}, string(dicom.MustGetBytes(v)))
		return strings.Split(strings.TrimSpace(s), "\\")
	}
	return nil
}

var dicomTags []TagReplacementTupel
var preserve map[string]bool

var fmt_local *message.Printer

// based on Wikipedia: / \ ? * : | " < >
// replace characters to create a valid directory name on all systems
var sanitizeFilenameReplacer *strings.Replacer = strings.NewReplacer("/", " ", "\\", "", "?", " ", "*", " ", ":", " ", "|", " ", "\"", " ", "<", " ", ">", " ")

// known DICOM modality codes (https://www.dicomlibrary.com/dicom/modality/, https://dicom.innolitics.com/ciods/digital-x-ray-image/dx-series/00080060)
var dicomModalityCodes = map[string]string{
	"AR":         "Autorefraction",
	"AS":         "Angioscopy",
	"ASMT":       "Content Assessment Results",
	"AU":         "Audio",
	"BDUS":       "Bone Densitometry (ultrasound)",
	"BI":         "Biomagnetic imaging",
	"BMD":        "Bone Densitometry (X-Ray)",
	"CD":         "Color flow Doppler",
	"CF":         "Cinefluorography",
	"CP":         "Colposcopy",
	"CR":         "Computed Radiography",
	"CS":         "Cystoscopy",
	"CT":         "Computed Tomography",
	"CTPROTOCOL": "CT Protocol Performed",
	"DD":         "Duplex Doppler",
	"DF":         "Digital fluoroscopy",
	"DG":         "Diaphanography",
	"DM":         "Digital microscopy",
	"DMS":        "Dermoscopy",
	"DOC":        "Document",
	"DS":         "Digital Subtraction Angiography",
	"DX":         "Digital Radiography",
	"EC":         "Echocardiography",
	"ECG":        "Electrocardiography",
	"EMG":        "Electromyography",
	"EOG":        "Electrooculography",
	"EPS":        "Cardiac Electrophysiology",
	"ES":         "Endoscopy",
	"FA":         "Fluorescein angiography",
	"FID":        "Fiducials",
	"FS":         "Fundoscopy",
	"GM":         "General Microscopy",
	"HC":         "Hard Copy",
	"HD":         "Hemodynamic Waveform",
	"IO":         "Intra-Oral Radiography",
	"IOL":        "Intraocular Lens Data",
	"IVOCT":      "Intravascular Optical Coherence Tomography",
	"IVUS":       "Intravascular Ultrasound",
	"KER":        "Keratometry",
	"KO":         "Key Object Selection",
	"LEN":        "Lensometry",
	"LP":         "Laparoscopy",
	"LS":         "Laser surface scan",
	"M3D":        "Model for 3D Manufacturing",
	"MA":         "Magnetic resonance angiography",
	"MG":         "Mammography",
	"MR":         "Magnetic Resonance",
	"MS":         "Magnetic resonance spectroscopy",
	"NM":         "Nuclear Medicine",
	"OAM":        "Ophthalmic Axial Measurements",
	"OCT":        "Optical Coherence Tomography (non-Ophthalmic)",
	"OP":         "Ophthalmic Photography",
	"OPM":        "Ophthalmic Mapping",
	"OPR":        "Ophthalmic Refraction",
	"OPT":        "Ophthalmic Tomography",
	"OPTBSV":     "Ophthalmic Tomography B-scan Volume Analysis",
	"OPTENF":     "Ophthalmic Tomography En Face",
	"OPV":        "Ophthalmic Visual Field",
	"OSS":        "Optical Surface Scan",
	"OT":         "Other",
	"PLAN":       "Plan",
	"PR":         "Presentation State",
	"PT":         "Positron emission tomography - PET",
	"PX":         "Panoramic X-Ray",
	"REG":        "Registration",
	"RESP":       "Respiratory Waveform",
	"RF":         "Radio Fluoroscopy",
	"RG":         "Radiographic imaging (conventional film/screen)",
	"RTDOSE":     "Radiotherapy Dose",
	"RTIMAGE":    "Radiotherapy Image",
	"RTPLAN":     "Radiotherapy Plan",
	"RTRECORD":   "RT Treatment Record",
	"RTSTRUCT":   "Radiotherapy Structure Set",
	"RWV":        "Real World Value Map",
	"SEG":        "Segmentation",
	"SM":         "Slide Microscopy",
	"SMR":        "Stereometric Relationship",
	"SR":         "SR Document",
	"SRF":        "Subjective Refraction",
	"ST":         "Single-photon emission computed tomography - SPECT",
	"STAIN":      "Automated Slide Stainer",
	"TG":         "Thermography",
	"US":         "Ultrasound",
	"VA":         "Visual Acuity",
	"VF":         "Videofluorography",
	"XA":         "X-Ray Angiography",
	"XC":         "External-camera Photography",
}

var (
	methodFlag       string
	verboseFlag      bool
	versionFlag      bool
	quietFlag        bool
	outputFolderFlag string
	outputFormatFlag string
	thoroughFlag     bool
	braveFlag        bool
	debugFlag        bool
	num_workers      int
	preserveFlag     string
	summaryFlag      string
	statsEnabled     bool // statistics are collected for the live display, the progress lines or -summary
)

func exitGracefully(err error) {
	fmt.Fprintf(os.Stderr, "error: %v\n", err)
	os.Exit(1)
}

func check(e error) {
	if e != nil {
		exitGracefully(e)
	}
}

var nonAlphanumericRegex = regexp.MustCompile(`[^a-zA-Z0-9 ]+`)

func clearString(str string) string {
	return nonAlphanumericRegex.ReplaceAllString(strings.Trim(str, " "), "-")
}

func copyFileContents(src, dst string) (bytesWritten int64, err error) {
	in, err := os.Open(src)
	if err != nil {
		return 0, err
	}
	defer in.Close()
	// O_EXCL: never overwrite, another worker may have created dst concurrently
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0666)
	if err != nil {
		return 0, err
	}
	defer func() {
		cerr := out.Close()
		if err == nil {
			err = cerr
		}
	}()
	if bytesWritten, err = io.Copy(out, in); err != nil {
		return 0, err
	}
	err = out.Sync()
	return bytesWritten, err
}

// createUnique calls create(path) for dst. If dst exists already (maybe created a
// moment ago by another worker) it retries with dst_001.ext, dst_002.ext, ... .
// create must fail with an fs.ErrExist error if the path exists, that makes
// reserving the file name atomic. Returns the path that was created.
func createUnique(dst string, create func(string) error) (string, error) {
	dir := filepath.Dir(dst)
	base := filepath.Base(dst)
	ext := filepath.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	path := dst
	for c := 1; ; c++ {
		err := create(path)
		if !errors.Is(err, fs.ErrExist) {
			if c > 1 {
				atomic.AddInt32(&renamedDuplicates, 1)
				if debugFlag {
					fmt.Fprintf(os.Stderr, "make file name unique: \"%s\"\n\n", path)
				}
			}
			return path, err
		}
		path = filepath.Join(dir, fmt.Sprintf("%s_%03d%s", stem, c, ext))
	}
}

func printMem() {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	log.Printf("System: %8d Inuse: %8d Released: %8d Objects: %6d\n", ms.HeapSys, ms.HeapInuse, ms.HeapReleased, ms.HeapObjects)
}

func populate(keyMap *map[tag.Tag]string, in_file string) {
	// put all values into the keyMap, overwrite previous values
	// reset the keyMap
	var numKeys int = len(*keyMap)

	dcm, err := os.Open(in_file)
	if err != nil {
		exitGracefully(fmt.Errorf("unable to open %s. Error: %v", in_file, err))
	}
	defer dcm.Close()

	data, err := io.ReadAll(dcm)
	if err != nil {
		exitGracefully(fmt.Errorf("unable to read file into memory for benchmark: %v", err))
	}

	r := bytes.NewReader(data)
	p, _ := dicom.NewParser(r, int64(len(data)), nil, dicom.SkipPixelData())

	var cc int = 0
	for err == nil {
		t, err := p.Next() // there is still a copy of this tag in p.Elements after this call, not needed...
		if err != nil {
			break
		}
		// t is a dicom.Element
		val, ok := (*keyMap)[t.Tag]
		if ok {
			if val == "" {
				v := t.Value.GetValue().([]string)
				if len(v) > 0 {
					(*keyMap)[t.Tag] = v[0]
				}
				cc = cc + 1 // we will use this even if the value is an empty string
				if cc == numKeys {
					break // we are done
				}
			}
		}
	}
}

// emptyFolderName replaces directory names that are empty because their tags have no value or do not exist.
// This keeps each folder level aligned with the DICOM values of the -folder template.
const emptyFolderName = "___"

// splitPath splits a relative path into its directory components and the file name (last element).
// Empty directory components and empty file names (e.g. from tags without a value) are replaced
// by emptyFolderName, an empty file name keeps its extension ("{SeriesDescription}.dcm" -> "___.dcm").
// The second return value is the number of replaced components.
func splitPath(path string) ([]string, int) {
	parts := strings.Split(filepath.ToSlash(path), "/")
	var res []string
	replaced := 0
	for _, p := range parts[:len(parts)-1] {
		switch p {
		case ".":
			continue
		case "":
			res = append(res, emptyFolderName)
			replaced++
		default:
			res = append(res, p)
		}
	}
	fname := parts[len(parts)-1]
	if ext := filepath.Ext(fname); strings.TrimSuffix(fname, ext) == "" {
		fname = emptyFolderName + ext
		replaced++
	}
	return append(res, fname), replaced
}

func isNum(s string) bool {
	for _, v := range s {
		if v < '0' || v > '9' {
			return false
		}
	}
	return true
}

// ---------------------------------------------------------------------------
// Archive support helpers
// ---------------------------------------------------------------------------

// getArchiveType returns the archive type string based on file extension.
// Returns "" if the path is not a recognized archive.
func getArchiveType(path string) string {
	lower := strings.ToLower(path)
	if strings.HasSuffix(lower, ".tar.bz2") || strings.HasSuffix(lower, ".tbz2") {
		return "tar.bz2"
	}
	if strings.HasSuffix(lower, ".tar.gz") || strings.HasSuffix(lower, ".tgz") {
		return "tar.gz"
	}
	if strings.HasSuffix(lower, ".zip") {
		return "zip"
	}
	if strings.HasSuffix(lower, ".tar") {
		return "tar"
	}
	return ""
}

// isArchiveFile returns true if the path has a recognized archive extension.
func isArchiveFile(path string) bool {
	return getArchiveType(path) != ""
}

// extractArchiveToTemp extracts an archive file to a temporary directory
// and returns the path to that directory.
func extractArchiveToTemp(archivePath string) (string, error) {
	archType := getArchiveType(archivePath)
	if archType == "" {
		return "", fmt.Errorf("unsupported archive type: %s", archivePath)
	}

	tempDir, err := os.MkdirTemp("", "sdcm-archive-*")
	if err != nil {
		return "", err
	}

	f, err := os.Open(archivePath)
	if err != nil {
		return "", err
	}
	defer f.Close()

	switch archType {
	case "zip":
		return extractZip(f, tempDir)
	case "tar", "tar.gz", "tgz", "tar.bz2", "tbz2":
		var reader io.Reader = f
		switch archType {
		case "tar.gz", "tgz":
			gr, err := gzip.NewReader(f)
			if err != nil {
				return "", err
			}
			reader = gr
		case "tar.bz2", "tbz2":
			reader = bzip2.NewReader(f)
		}
		return extractTar(reader, tempDir)
	}

	return "", fmt.Errorf("unsupported archive type: %s", archType)
}

// extractZip extracts a zip archive to a temp directory.
func extractZip(f *os.File, tempDir string) (string, error) {
	info, err := f.Stat()
	if err != nil {
		return "", err
	}

	r, err := zip.NewReader(f, info.Size())
	if err != nil {
		return "", err
	}

	for _, file := range r.File {
		rc, err := file.Open()
		if err != nil {
			return "", err
		}

		destPath := filepath.Join(tempDir, file.Name)

		if file.FileInfo().IsDir() {
			if err := os.MkdirAll(destPath, 0755); err != nil {
				rc.Close()
				return "", err
			}
		} else {
			if err := os.MkdirAll(filepath.Dir(destPath), 0755); err != nil {
				rc.Close()
				return "", err
			}

			outFile, err := os.Create(destPath)
			if err != nil {
				rc.Close()
				return "", err
			}
			if _, err := io.Copy(outFile, rc); err != nil {
				outFile.Close()
				rc.Close()
				return "", err
			}
			outFile.Close()
		}
		rc.Close()
	}

	return tempDir, nil
}

// extractTar extracts a tar archive (possibly decompressed) to a temp directory.
func extractTar(r io.Reader, tempDir string) (string, error) {
	tr := tar.NewReader(r)

	for {
		header, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", err
		}

		destPath := filepath.Join(tempDir, header.Name)

		switch header.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(destPath, 0755); err != nil {
				return "", err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(destPath), 0755); err != nil {
				return "", err
			}
			outFile, err := os.Create(destPath)
			if err != nil {
				return "", err
			}
			if _, err := io.Copy(outFile, tr); err != nil {
				outFile.Close()
				return "", err
			}
			outFile.Close()
		}
	}

	return tempDir, nil
}

// archiveWriter defines the interface for writing files into various archive formats.
type archiveWriter interface {
	// WriteFile adds a file to the archive.
	// name is the path within the archive (e.g., "PatientID/StudyDate/...").
	// src is the local file path to read from.
	WriteFile(name string, src string) (int64, error)
	// Close finalizes and writes the archive footer.
	Close() error
}

// zipArchiveWriter implements archiveWriter for zip format.
type zipArchiveWriter struct {
	mu sync.Mutex
	w  *zip.Writer
	f  *os.File
}

func newZipArchiveWriter(path string) (*zipArchiveWriter, error) {
	f, err := os.Create(path)
	if err != nil {
		return nil, err
	}
	return &zipArchiveWriter{w: zip.NewWriter(f), f: f}, nil
}

func (z *zipArchiveWriter) WriteFile(name string, src string) (int64, error) {
	z.mu.Lock()
	defer z.mu.Unlock()
	file, err := os.Open(src)
	if err != nil {
		return 0, err
	}
	defer file.Close()

	w, err := z.w.Create(name)
	if err != nil {
		return 0, err
	}
	bw, err := io.Copy(w, file)
	return bw, err
}

func (z *zipArchiveWriter) Close() error {
	err := z.w.Close()
	if cerr := z.f.Close(); cerr != nil && err == nil {
		err = cerr
	}
	return err
}

// tarArchiveWriter implements archiveWriter for plain tar format.
type tarArchiveWriter struct {
	mu sync.Mutex
	w  *tar.Writer
	f  *os.File
}

func newTarArchiveWriter(path string) (*tarArchiveWriter, error) {
	f, err := os.Create(path)
	if err != nil {
		return nil, err
	}
	return &tarArchiveWriter{w: tar.NewWriter(f), f: f}, nil
}

func (t *tarArchiveWriter) WriteFile(name string, src string) (int64, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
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
		Name:    name,
		Size:    info.Size(),
		Mode:    int64(info.Mode()),
		ModTime: info.ModTime(),
	}
	if err := t.w.WriteHeader(header); err != nil {
		return 0, err
	}
	bw, err := io.Copy(t.w, file)
	return bw, err
}

func (t *tarArchiveWriter) Close() error {
	err := t.w.Close()
	if cerr := t.f.Close(); cerr != nil && err == nil {
		err = cerr
	}
	return err
}

// tarGzipArchiveWriter implements archiveWriter for tar.gz format.
type tarGzipArchiveWriter struct {
	mu sync.Mutex
	w  *tar.Writer
	g  *gzip.Writer
	f  *os.File
}

func newTarGzipArchiveWriter(path string) (*tarGzipArchiveWriter, error) {
	f, err := os.Create(path)
	if err != nil {
		return nil, err
	}
	g := gzip.NewWriter(f)
	return &tarGzipArchiveWriter{w: tar.NewWriter(g), g: g, f: f}, nil
}

func (t *tarGzipArchiveWriter) WriteFile(name string, src string) (int64, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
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
		Name:    name,
		Size:    info.Size(),
		Mode:    int64(info.Mode()),
		ModTime: info.ModTime(),
	}
	if err := t.w.WriteHeader(header); err != nil {
		return 0, err
	}
	bw, err := io.Copy(t.w, file)
	return bw, err
}

func (t *tarGzipArchiveWriter) Close() error {
	err := t.w.Close()
	if gerr := t.g.Close(); err == nil {
		err = gerr
	}
	if cerr := t.f.Close(); err == nil {
		err = cerr
	}
	return err
}

// tarBzip2ArchiveWriter implements archiveWriter for tar.bz2 format.
type tarBzip2ArchiveWriter struct {
	mu sync.Mutex
	w  *tar.Writer
	f  *os.File
}

func newTarBzip2ArchiveWriter(path string) (*tarBzip2ArchiveWriter, error) {
	f, err := os.Create(path)
	if err != nil {
		return nil, err
	}
	return &tarBzip2ArchiveWriter{w: tar.NewWriter(f), f: f}, nil
}

func (t *tarBzip2ArchiveWriter) WriteFile(name string, src string) (int64, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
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
		Name:    name,
		Size:    info.Size(),
		Mode:    int64(info.Mode()),
		ModTime: info.ModTime(),
	}
	if err := t.w.WriteHeader(header); err != nil {
		return 0, err
	}
	bw, err := io.Copy(t.w, file)
	return bw, err
}

func (t *tarBzip2ArchiveWriter) Close() error {
	err := t.w.Close()
	if cerr := t.f.Close(); err == nil {
		err = cerr
	}
	return err
}

// createArchiveWriter creates an archiveWriter based on the output path extension.
func createArchiveWriter(path string) (archiveWriter, error) {
	switch getArchiveType(path) {
	case "zip":
		return newZipArchiveWriter(path)
	case "tar":
		return newTarArchiveWriter(path)
	case "tar.gz", "tgz":
		return newTarGzipArchiveWriter(path)
	case "tar.bz2", "tbz2":
		return newTarBzip2ArchiveWriter(path)
	default:
		return nil, fmt.Errorf("unsupported archive type for output: %s", path)
	}
}

// ---------------------------------------------------------------------------
// End of archive support helpers
// ---------------------------------------------------------------------------

// inSize is the size of the input file in bytes, it is used for the size per modality statistics.
func processDataset(dataset dicom.Dataset, path string, oOrderPath string, in_file string, inSize int64) error {
	// in some special cases we want to skip this DICOM, e.g. DICOMDIR
	val, err := dataset.FindElementByTag(tag.MediaStorageSOPClassUID)
	if err == nil {
		if vs := valueToStrings(val.Value); len(vs) > 0 && vs[0] == "1.2.840.10008.1.3.10" {
			// skip MediaStorageDirectoryStorage
			nSkip := countSkip(&skipDICOMDIR)
			if debugFlag {
				fmt.Fprintf(os.Stderr, "[%d] ignore DICOMDIR file: \"%s\"\n\n", nSkip, path)
			}
			return nil
		}
	}

	// go through all tags we need and pull those, use a map of tag.Tag as key and string as value
	// use together with dicomTags (tag.Tag as key and "{bla}" as value).
	dicomVals := make(map[tag.Tag][]string, 0)
	for index := range dicomTags {
		key := dicomTags[index].Key
		if _, ok := dicomVals[key]; ok {
			continue // same tag referenced more than once
		}
		dicomVals[key] = []string{""} // use an empty string if the tag does not exist or has no value
		if val, err := dataset.FindElementByTag(key); err == nil {
			vs := valueToStrings(val.Value)
			if len(vs) > 0 {
				dicomVals[key] = make([]string, len(vs))
				for i, s := range vs {
					dicomVals[key][i] = sanitizeFilenameReplacer.Replace(s)
				}
			}
		}
	}

	// now create the folder structure based on outputFolderFlag, treat the last entry as filename
	pps := outputFolderFlag
	for _, tu := range dicomTags {
		values := dicomVals[tu.Key]

		// select the value: a single field if an index is given, otherwise all fields
		var replacement string
		if tu.Index >= 0 {
			if tu.Index < len(values) {
				replacement = values[tu.Index]
			}
			values = []string{replacement}
		} else {
			replacement = strings.Join(values, "_")
			// TODO: this special treatment of numeric values should be extended to all variables.
			// For example something like this could work: {PixelSpacing[0]%.3f}
			if tu.Key == tag.SeriesNumber {
				if sn, err := strconv.Atoi(values[0]); err == nil {
					replacement = fmt.Sprintf("%03d", sn)
				}
			}
		}

		// filter: with an index the selected field has to match, without an index any field may match
		if tu.Filter != nil {
			matched := false
			for _, v := range values {
				if tu.Filter.MatchString(v) {
					matched = true
					break
				}
			}
			if !matched {
				nSkip := countSkip(&skipFilter)
				if debugFlag {
					fmt.Fprintf(os.Stderr, "[%d] ignore file, %s does not match filter: \"%s\"\n\n", nSkip, tu.Value, path)
				}
				return nil
			}
		}

		pps = strings.ReplaceAll(pps, tu.Value, replacement)
	}

	// keep track of the patients, studies, series, modalities etc. for the live display
	var fstat fileStat
	if statsEnabled {
		fstat = newFileStat(dataset)
	}

	// reserve a unique number for this file, every worker gets a different value for {counter}
	fileIndex := atomic.AddInt32(&counter, 1) - 1
	pps = strings.Replace(pps, "{counter}", fmt.Sprintf("%06d", fileIndex), -1)
	pps = strings.Replace(pps, " ", "-", -1) // remove spaces

	pathPieces, emptyParts := splitPath(pps)
	if emptyParts > 0 {
		atomic.AddInt32(&emptyTagFiles, 1)
	}
	var fname string
	var outputPath string
	var outputPathFileName string

	// When writing to an archive, skip filesystem directory creation.
	// The archive writer handles writing files directly.
	if isArchiveFile(output) {
		fname = pathPieces[len(pathPieces)-1]
		outputPath = ""
		outputPathFileName = ""
	} else {
		piece := 0
		oOrderPatientPath := oOrderPath
		for piece < len(pathPieces)-1 {
			// this loop will concurrently try to create these folders, maybe they exist already even if we get an error in Mkdir
			oOrderPatientPath = filepath.Join(oOrderPatientPath, pathPieces[piece])
			if _, err := os.Stat(oOrderPatientPath); os.IsNotExist(err) {
				err := os.Mkdir(oOrderPatientPath, 0755)
				if err != nil {
					if _, err2 := os.Stat(oOrderPatientPath); os.IsNotExist(err2) {
						exitGracefully(fmt.Errorf("could not create data directory %s (%s)", oOrderPatientPath, err))
					}
				}
			}
			piece = piece + 1
		}
		fname = pathPieces[len(pathPieces)-1]
		outputPath = oOrderPatientPath
		outputPathFileName = fmt.Sprintf("%s/%s", outputPath, fname)
		// If the file name exists already a _001 suffix is added when the file is
		// created (createUnique), the suffix does not change the directory.
		// Check if outputPathFileName is still part of the output folder.
		// This is a security check to prevent writing files outside of the output folder.
		// The output folder may have been given as a relative path; compare absolute paths
		// because the global "output" is absolute.
		outputPathFileName = filepath.Clean(outputPathFileName)
		absOutputPathFileName, err := filepath.Abs(outputPathFileName)
		if err != nil {
			exitGracefully(fmt.Errorf("could not resolve output file path \"%s\" (%s)", outputPathFileName, err))
		}
		outputPrefix := output
		if !strings.HasSuffix(outputPrefix, string(filepath.Separator)) {
			outputPrefix += string(filepath.Separator)
		}
		if absOutputPathFileName != output && !strings.HasPrefix(absOutputPathFileName, outputPrefix) {
			exitGracefully(fmt.Errorf("operation not allowed, output file path \"%s\" would be outside the output folder \"%s\"", absOutputPathFileName, output))
		}
	}

	var bw int64 = 0
	err = nil
	// Handle archive output before methodFlag checks.
	// The archive output branch is in the else-if chain, but when methodFlag == "copy"
	// (the default), the first if block is entered and the else-if chain is skipped.
	if isArchiveFile(output) {
		if archiveWriterInstance != nil {
			archivePath := strings.Join(pathPieces[:len(pathPieces)-1], string(filepath.Separator))
			fname := pathPieces[len(pathPieces)-1]
			if archivePath != "" {
				archivePath = archivePath + string(filepath.Separator) + fname
			}
			abw, err := archiveWriterInstance.WriteFile(archivePath, in_file)
			if err != nil {
				fmt.Fprintf(os.Stderr, "Warning: could not write %s to archive: %s\n", fname, err)
			} else {
				bw += abw
			}
		}
	}
	if methodFlag == "copy" {
		// Skip copy when writing to an archive — the archive writer handles it.
		if !isArchiveFile(output) {
			outputPathFileName, err = createUnique(outputPathFileName, func(p string) error {
				var e error
				bw, e = copyFileContents(in_file, p)
				return e
			})
			// if we really copy the file we can also check for preserve
			_, ok := preserve["timestamp"]
			if ok {
				t, err := times.Stat(in_file)
				if err != nil {
					fmt.Fprintf(os.Stderr, "error, could not stat the output file")
				} else {
					os.Chtimes(outputPathFileName, t.AccessTime(), t.ModTime())
				}
			}
		}
	} else if methodFlag == "link" {
		// Validate that the symlink target resolves within the input tree.
		// Without this, a maliciously-named file (e.g. "../../etc/passwd.dcm")
		// could resolve outside InputDataPath and be linked to an arbitrary location.
		//cleanTarget, err := filepath.Abs(in_file)
		//if err != nil {
		//	exitGracefully(fmt.Errorf("could not resolve symlink target %s: %v", in_file, err))
		//}
		//cleanTarget = filepath.Clean(cleanTarget)
		// Ensure InputDataPath ends with a separator so "/data" doesn't
		// falsely match "/data_backup".
		//inputPrefix := InputDataPath
		//if !strings.HasSuffix(inputPrefix, string(filepath.Separator)) {
		//	inputPrefix += string(filepath.Separator)
		//}
		//if cleanTarget != InputDataPath && !strings.HasPrefix(cleanTarget, inputPrefix) {
		//	exitGracefully(fmt.Errorf("symlink target %s resolves outside input folder %s", in_file, InputDataPath))
		//}
		// os.Symlink fails with fs.ErrExist if the name is taken, createUnique picks the next free name
		if outputPathFileName, err = createUnique(outputPathFileName, func(p string) error {
			return os.Symlink(in_file, p)
		}); err != nil {
			fmt.Fprintf(os.Stderr, "Warning: could not create symlink %s for \"%s\", \"%s\"\n", in_file, outputPathFileName, err)
		}
	} else if methodFlag == "emptyfile" { // TODO: do we keep this option?
		// don't do anything else
		outputPathFileName, err = createUnique(outputPathFileName, func(p string) error {
			emptyfile, e := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0666)
			if e != nil {
				return e
			}
			return emptyfile.Close()
		})
		if err != nil {
			log.Fatal(err)
		}
		log.Println("Create empty file:", outputPathFileName)
	} else if methodFlag == "dirs_only" { // TODO: do we keep this option?
		// don't do anything else
		// remove the filename (keep the directory)
		// this works only if we have something left after removing the filename
		opfn := filepath.Dir(outputPathFileName)
		if (len(opfn) == 0) || (opfn == ".") {
			// error out here, empty path will not be created
			fmt.Fprintln(os.Stderr, fmt.Errorf("cannot create an empty directory path with dirs_only option, please check your -folder/-format setting and include a directory + a filename (like {counter}.dcm) even if you only want to create directories"))
		}
		os.MkdirAll(opfn, os.ModePerm)
	} else {
		// instead of copy we assume we want a symbolic link
		exitGracefully(fmt.Errorf("unknown option \"%s\" for method flag, we support only \"copy\" (default), \"link\" and \"dirs_only\"", methodFlag))
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
	}
	atomic.AddInt64(&bytesWritten, bw)
	if statsEnabled {
		fstat.Bytes = inSize // input size, bw is 0 for -method link and dirs_only
		fileStatsChan <- fstat
	}
	return err
}

// the path we get does not have the input path prefixed
func walkFunc(path string, info os.FileInfo, err error) error {
	if info == nil {
		// might happen if the directory name does not exist...
		return nil
	}

	// func(path string, info os.FileInfo, err error) error {
	if info.IsDir() {
		return nil
	}
	if err != nil {
		return err
	}

	// worker activity for the live display
	atomic.AddInt32(&activeWorkers, 1)
	workStart := time.Now()
	defer func() {
		atomic.AddInt64(&workerBusyNanos, int64(time.Since(workStart)))
		atomic.AddInt32(&activeWorkers, -1)
	}()

	// print progress every second at least
	//spinner_c = int(math.Round(time.Since(startTime).Seconds()))
	//if !quietFlag && ((counter+counterError)%100 == 0) || (spinner_c != old_spinner_c) {
	//	numPatients := 0
	//	listPatients.Range(func(key, value interface{}) bool {
	//		numPatients = numPatients + 1
	//		return true
	//	})
	//	numStudies := 0
	//	listStudies.Range(func(key, value interface{}) bool {
	//		numStudies = numStudies + 1
	//		return true
	//	})
	//	numSeries := 0
	//	listSeries.Range(func(key, value interface{}) bool {
	//		numSeries = numSeries + 1
	//		return true
	//	})
	//	fmt_local.Printf("\033[A\033[2K\033[94;49m%s%d\033[37m [%.0f files / s] P %d S %d S %d [S %d]\033[39m\033[49m\n", spinner[(spinner_c)%len(spinner)], counter, (float64(counter))/time.Since(startTime).Seconds(), numPatients, numStudies, numSeries, counterError)
	//}
	//old_spinner_c = spinner_c

	// we can filter out files that take a long time if we allow only
	//  - files without an extension, or
	//  - files with .dcm as extension
	//  - files with an extension that contains only numbers (files named by UID)
	if !thoroughFlag && filepath.Ext(path) != "" {
		if strings.ToLower(filepath.Ext(path)) != ".dcm" && !isNum(filepath.Ext(path)[1:]) && len(filepath.Ext(path)) < 5 {
			nSkip := countSkip(&skipExtension)
			log.Printf("[%d] ignore file due to file extension: \"%s\"\n", nSkip, path)
			if debugFlag {
				fmt.Fprintf(os.Stderr, "[%d] ignore file due to file extension: \"%s\"\n", nSkip, path)
			}
			return nil // ignore this file
		}
	}

	//fmt.Printf("\033[2J\n")

	dest_path := ProcessDataPath
	//fmt.Println("look at file: ", path)

	// Create the output path in some standard way
	oOrderPath := dest_path
	if _, err := os.Stat(oOrderPath); os.IsNotExist(err) {
		err := os.Mkdir(oOrderPath, 0755)
		if err != nil {
			exitGracefully(fmt.Errorf("could not create output data directory %s", oOrderPath))
		}
		//} else if errors.Is(err, fs.ErrPermission) {
		//	exitGracefully(fmt.Errorf("could not create output data directory %s, %s", oOrderPath, err))
	} else if err != nil {
		exitGracefully(fmt.Errorf("could not create output data directory %s, %s", oOrderPath, err))
	}
	in_file := filepath.Join(InputDataPath, path)
	in_file = filepath.Clean(in_file)

	// Check each path component for symlinks pointing outside the input folder.
	// This handles directory symlinks that lead to files outside the input tree.
	relPath := strings.TrimPrefix(in_file, InputDataPath)
	relPath = strings.TrimPrefix(relPath, string(filepath.Separator))
	checkPath := InputDataPath
	for _, component := range strings.Split(relPath, string(filepath.Separator)) {
		if component == "" {
			continue
		}
		checkPath = filepath.Join(checkPath, component)
		if info, err := os.Lstat(checkPath); err == nil && info.Mode()&os.ModeSymlink != 0 {
			// Resolve the whole chain of links (a -> b -> c), a single Readlink would
			// only see the first hop. Compare with the resolved input folder because
			// the input folder itself may be below a symlink (/tmp -> /private/tmp).
			linkTarget, err := filepath.EvalSymlinks(checkPath)
			inputRoot, err2 := filepath.EvalSymlinks(InputDataPath)
			inputPrefix := inputRoot
			if !strings.HasSuffix(inputPrefix, string(filepath.Separator)) {
				inputPrefix += string(filepath.Separator)
			}
			if err != nil || err2 != nil || (linkTarget != inputRoot && !strings.HasPrefix(linkTarget, inputPrefix)) {
				// Skip this file (do not read it) but keep sorting the rest of the input.
				nSkip := countSkip(&skipOutside)
				log.Printf("[%d] ignore file, symlink %s resolves outside input folder %s\n\n", nSkip, checkPath, InputDataPath)
				if debugFlag {
					fmt.Fprintf(os.Stderr, "[%d] ignore file, symlink %s resolves outside input folder %s\n\n", nSkip, checkPath, InputDataPath)
				}
				return nil
			}
		}
	}

	// check if in_file is still part of the input folder (in resolved path), this is a security check to prevent reading files outside of the input folder
	inputPrefix := InputDataPath
	if !strings.HasSuffix(inputPrefix, string(filepath.Separator)) {
		inputPrefix += string(filepath.Separator)
	}
	if !strings.HasPrefix(in_file, inputPrefix) {
		exitGracefully(fmt.Errorf("input file path \"%s\" is outside the input folder \"%s\"", in_file, InputDataPath))
	}

	// Ok, we can try to be faster if we do not read the whole set, we would like
	// to also stop parsing after we have all the keys we need.
	// BenchmarkParser_NextAPI

	// Parse the DICOM file
	dataset, err := parseDICOMFile(in_file)

	if err == nil {
		if processDataset(dataset, path, oOrderPath, in_file, info.Size()) == nil {
			return nil
		}
	} else {
		nSkip := countSkip(&skipUnreadable)
		log.Printf("[%d] ignore file, cannot read as DICOM: \"%s\"\n\n", nSkip, path)
		if debugFlag {
			fmt.Fprintf(os.Stderr, "[%d] ignore file, cannot read as DICOM: \"%s\"\n\n", nSkip, path)
		}
	}

	return nil
}

// parseDICOMFile reads a DICOM file without its pixel data. The dicom library
// panics on some malformed files (for example a sequence that contains an
// element that is not an item), such a panic is returned as an error so that
// the file is skipped as unreadable instead of stopping sdcm.
func parseDICOMFile(in_file string) (dataset dicom.Dataset, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("malformed DICOM file: %v", r)
		}
	}()
	return dicom.ParseFile(in_file, nil, dicom.SkipPixelData())
}

var sizes = []string{"B", "kB", "MB", "GB", "TB", "PB", "EB"}

func FormatFileSize(s float64, base float64) string {
	unitsLimit := len(sizes)
	i := 0
	for s >= base && i < unitsLimit {
		s = s / base
		i++
	}

	f := "%.0f %s"
	if i > 1 {
		f = "%.2f %s"
	}

	return fmt.Sprintf(f, s, sizes[i])
}

func sort_dicoms(source_paths []string, dest_path string) int32 {
	destination_path := dest_path

	// Create archive writer early (before the loop) so the defer covers all
	// source paths and stays open while concurrent goroutines are writing.
	var archiveErr error
	if isArchiveFile(dest_path) {
		archiveWriterInstance, archiveErr = createArchiveWriter(dest_path)
		if archiveErr != nil {
			exitGracefully(archiveErr)
		}
		defer func() {
			if archiveWriterInstance != nil {
				archiveWriterInstance.Close()
			}
		}()
	} else if _, err := os.Stat(destination_path); os.IsNotExist(err) {
		err := os.Mkdir(destination_path, 0755)
		if err != nil {
			log.Fatal(err)
			exitGracefully(fmt.Errorf("could not create output directory \"%s\", %s", destination_path, err.Error()))
		}
	}
	// storing information in global objects
	// the live display reads these concurrently, startTime is set in main before the display starts
	atomic.StoreInt32(&counter, 0)
	atomic.StoreInt32(&counterError, 0)
	atomic.StoreInt64(&bytesWritten, 0)
	//if !quietFlag {
	//	fmt.Printf("\n")
	//}
	for _, source_path := range source_paths {
		// Check if input is an archive file
		if isArchiveFile(source_path) {
			extracted, err := extractArchiveToTemp(source_path)
			if err != nil {
				fmt.Fprintf(os.Stderr, "Error: failed to extract archive %s: %s, skip folder\n", source_path, err.Error())
				continue
			}
			// Clean up temp directory after processing
			defer os.RemoveAll(extracted)
			InputDataPath = extracted
		} else {
			InputDataPath = source_path
		}
		ProcessDataPath = dest_path

		cwalk.NumWorkers = num_workers
		cwalk.BufferSize = cwalk.NumWorkers
		err := cwalk.WalkWithSymlinks(InputDataPath, walkFunc)
		var walkErrors cwalk.WalkerErrorList
		if errors.As(err, &walkErrors) {
			// The walk finished but some entries could not be read. Broken symlinks
			// are common (links into an unmounted drive), count them as skipped
			// instead of printing one line per file.
			var nBroken int32 = 0
			for _, we := range walkErrors.ErrorList {
				if strings.HasPrefix(we.Error(), "Broken symlink: ") {
					nBroken++
					countSkip(&skipBrokenLink)
					if debugFlag {
						fmt.Fprintf(os.Stderr, "ignore file, %s\n", we.Error())
					}
					continue
				}
				fmt.Fprintf(os.Stderr, "Warning: %s (input %s)\n", we.Error(), InputDataPath)
			}
			if nBroken > 0 {
				fmt.Fprintf(os.Stderr, "Warning: skipped %d broken symlinks in %s (use -debug to list them)\n", nBroken, InputDataPath)
			}
		} else if err != nil {
			fmt.Fprintf(os.Stderr, "Error: input directory does not exist (%s). Internal error: \"%s\", skip folder\n", InputDataPath, err.Error())
			/*for i, errors := range err.(cwalk.WalkerErrorList).ErrorList {
				fmt.Printf("Error [%d]: %s\n", i, errors)
			}*/
		}
	}
	return atomic.LoadInt32(&counter)
}

type SeriesInstanceUIDWithName struct {
	SeriesInstanceUID string
	StudyInstanceUID  string
	PatientName       string
	Name              string
	Order             int
}

func IsEmpty(name string) (bool, error) {
	f, err := os.Open(name)
	if err != nil {
		return false, err
	}
	defer f.Close()

	_, err = f.Readdirnames(1) // Or f.Readdir(1)
	if err == io.EOF {
		return true, nil
	}
	return false, err // Either not empty or error, suits both cases
}

func translateStringOrFile(outputFolderFlag string) string {
	outputFolderFlag = strings.Trim(outputFolderFlag, " ") // remove any leading or trailing spaces
	if outputFolderFlag[0] == '@' {                        // should we read this as a filename?
		outputFolderFlag = outputFolderFlag[1:]
		// only allow to read files with extension of .txt or .fmt
		if !strings.HasSuffix(outputFolderFlag, ".txt") && !strings.HasSuffix(outputFolderFlag, ".fmt") {
			exitGracefully(fmt.Errorf("the path to folder file \"%s\" must have an extension of .txt or .fmt", outputFolderFlag))
		}

		if _, err := os.Stat(outputFolderFlag); errors.Is(err, os.ErrNotExist) {
			exitGracefully(fmt.Errorf("the path to folder file \"%s\" could not be found", outputFolderFlag))
		}
		b, err := os.ReadFile(outputFolderFlag) // just pass the file name
		if err != nil {
			exitGracefully(fmt.Errorf("file %s could not be read (%s)", outputFolderFlag, err))
		}
		outputFolderFlag = string(b)
		// remove lines that start with '#'
		s_list := strings.Split(strings.ReplaceAll(outputFolderFlag, "\r\n", "\n"), "\n")
		var new_list []string
		for _, ss := range s_list {
			ar := strings.Split(ss, "#")
			new_list = append(new_list, ar[0]) // remember the part before the comment character
		}
		outputFolderFlag = strings.Join(new_list, "")
	}
	re := regexp.MustCompile(`\r?\n`) // remove new lines
	outputFolderFlag = re.ReplaceAllString(outputFolderFlag, "")
	outputFolderFlag = strings.Replace(outputFolderFlag, "\t", "", -1) // do not allow tabs
	outputFolderFlag = strings.Replace(outputFolderFlag, " ", "", -1)  // do not allow spaces
	return outputFolderFlag
}

// -- string Value
type stringValue string

func newStringValue(val string, p *string) *stringValue {
	*p = val
	return (*stringValue)(p)
}

func (s *stringValue) Set(val string) error {
	*s = stringValue(val)
	return nil
}

func (s *stringValue) Get() any { return string(*s) }

func (s *stringValue) String() string { return string(*s) }

type Value interface {
	String() string
	Set(string) error
}

// isZeroValue determines whether the string represents the zero
// value for a flag.
func isZeroValue(flag *flag.Flag, value string) (ok bool, err error) {
	// Build a zero value of the flag's Value type, and see if the
	// result of calling its String method equals the value passed in.
	// This works unless the Value type is itself an interface type.
	typ := reflect.TypeOf(flag.Value)
	var z reflect.Value
	if typ.Kind() == reflect.Pointer {
		z = reflect.New(typ.Elem())
	} else {
		z = reflect.Zero(typ)
	}
	// Catch panics calling the String method, which shouldn't prevent the
	// usage message from being printed, but that we should report to the
	// user so that they know to fix their code.
	defer func() {
		if e := recover(); e != nil {
			if typ.Kind() == reflect.Pointer {
				typ = typ.Elem()
			}
			err = fmt.Errorf("panic calling String method on zero %v for flag %s: %v", typ, flag.Name, e)
		}
	}()
	return value == z.Interface().(Value).String(), nil
}

func MyPrintDefaults(f *flag.FlagSet) {
	var isZeroValueErrs []error
	f.VisitAll(func(flag *flag.Flag) {
		var b strings.Builder
		fmt.Fprintf(&b, "  -%s", flag.Name) // Two spaces before -; see next two comments.
		//name := flag.Name
		usage := flag.Usage
		//name, usage := flag.UnquoteUsage(flag)
		//if len(name) > 0 {
		//	b.WriteString(" ")
		//	b.WriteString(name)
		//}
		// Boolean flags of one ASCII letter are so common we
		// treat them specially, putting their usage on the same line.
		if b.Len() <= 4 { // space, space, '-', 'x'.
			b.WriteString("\t")
		} else {
			// Four spaces before the tab triggers good alignment
			// for both 4- and 8-space tab stops.
			b.WriteString("\n    \t")
		}
		b.WriteString(strings.ReplaceAll(usage, "\n", "\n    \t"))

		// Print the default value only if it differs to the zero value
		// for this flag type.
		if isZero, err := isZeroValue(flag, flag.DefValue); err != nil {
			isZeroValueErrs = append(isZeroValueErrs, err)
		} else if !isZero {
			if _, ok := flag.Value.(*stringValue); ok {
				// put quotes on the value
				fmt.Fprintf(&b, " (default %q)", flag.DefValue)
			} else {
				fmt.Fprintf(&b, " (default %v)", flag.DefValue)
			}
		}
		fmt.Fprint(f.Output(), b.String(), "\n")
	})
	// If calling String on any zero flag.Values triggered a panic, print
	// the messages after the full set of defaults so that the programmer
	// knows to fix the panic.
	if errs := isZeroValueErrs; len(errs) > 0 {
		fmt.Fprintln(f.Output())
		for _, err := range errs {
			fmt.Fprintln(f.Output(), err)
		}
	}
}

// Check if stdout is a terminal and not a pipe or redirect.
func IsTerminal(f *os.File) bool {
	stat, err := f.Stat()
	if err != nil {
		return false
	}
	return (stat.Mode() & os.ModeCharDevice) != 0
}

func main() {

	// Server for pprof
	//go func() {
	//	fmt.Println(http.ListenAndServe("localhost:6060", nil))
	//}()

	fmt_local = message.NewPrinter(message.MatchLanguage("en"))

	//rand.Seed(time.Now().UnixNano())
	// disable logging
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "\n\033[1mNAME\033[0m\n\t%s - sort DICOM files into folders or archives\n\n", os.Args[0])
		fmt.Fprintf(os.Stderr, "\033[1mUSAGE\033[0m\n\t%s (input folder | archive) [(input folder | archive) ...] (output folder | archive)\n", os.Args[0])
		fmt.Fprintf(os.Stderr, "\n\033[1mDESCRIPTION\033[0m\n\t\033[1msdcm\033[0m copies DICOM files from one or more input sources to an output location.\n")
		fmt.Fprintf(os.Stderr, "\tThe output directory tree structure is user-defined and based on DICOM meta-data.\n")
		fmt.Fprintf(os.Stderr, "\tBoth input and output can be regular folders or compressed archives.\n")
		fmt.Fprintf(os.Stderr, "\tWhen the input path ends with a recognized archive extension (.zip, .tar, .tar.gz, .tgz,\n")
		fmt.Fprintf(os.Stderr, "\t.tar.bz2, .tbz2), the archive is automatically extracted before processing.\n")
		fmt.Fprintf(os.Stderr, "\tWhen the output path ends with a recognized archive extension, files are written\n")
		fmt.Fprintf(os.Stderr, "\tdirectly into the archive instead of creating a folder structure.\n\n")
		fmt.Fprintf(os.Stderr, "\tArchive detection is automatic based on file extension.\n\n")
		fmt.Fprintf(os.Stderr, "\tAdditionally to named DICOM tags a numeric '{counter}' variable can be used. The argument to option 'folder' will be interpreted\n")
		fmt.Fprintf(os.Stderr, "\tas a filename, if it starts with an '@'-character. The file may contain the folder path as text.\n\n")
		fmt.Fprintf(os.Stderr, "\t\t# Example format path file for sdcm\n")
		fmt.Fprintf(os.Stderr, "\t\t# Text after a '#' character is ignored. Spaces are also ignored.\n")
		fmt.Fprintf(os.Stderr, "\t\t# Uses empty strings if tags have no value or do not exist.\n")
		fmt.Fprintf(os.Stderr, "\t\t# Use this template with (save as default_format):\n")
		fmt.Fprintf(os.Stderr, "\t\t#     sdcm -format @default_format (input folder) (output folder)\n")
		fmt.Fprintf(os.Stderr, "\t\n")
		fmt.Fprintf(os.Stderr, "\t\t{PatientID}_{PatientName}/\n")
		fmt.Fprintf(os.Stderr, "\t\t\t{StudyDate}_{StudyTime}/\n")
		fmt.Fprintf(os.Stderr, "\t\t\t\t{SeriesNumber}_{SeriesDescription}/\n")
		fmt.Fprintf(os.Stderr, "\t\t\t\t\t{Modality}_{SOPInstanceUID}.dcm\n")
		fmt.Fprintf(os.Stderr, "\n\tA folder or file name that is empty because its tags have no value or do not exist is replaced by '___'.\n")
		fmt.Fprintf(os.Stderr, "\n\tTags can be specified by name or as group,element in hexadecimal notation.\n")
		fmt.Fprintf(os.Stderr, "\n\tExample:\n")
		fmt.Fprintf(os.Stderr, "\t\t{0010,0020} or {(0010,0020)} is the same as {PatientID}\n")
		fmt.Fprintf(os.Stderr, "\n\tIf a tag value consists of a list, all list elements are concatenated with underscores.")
		fmt.Fprintf(os.Stderr, "\n\tAddress individual fields with a bracket notation (<tag>[<index>]).\n")
		fmt.Fprintf(os.Stderr, "\n\tExample:\n")
		fmt.Fprintf(os.Stderr, "\t\t{PixelSpacing[0]}_{PixelSpacing[1]}\n")
		fmt.Fprintf(os.Stderr, "\n\tTo filter for specific DICOM files add a regular expression to the DICOM tag after '=='.\n")
		fmt.Fprintf(os.Stderr, "\tWithout an index the file is kept if any field of the tag matches, with an index\n")
		fmt.Fprintf(os.Stderr, "\tonly the selected field is tested.\n")
		fmt.Fprintf(os.Stderr, "\n\tExample:\n")
		fmt.Fprintf(os.Stderr, "\t\t{Modality==(MR|CT)}\n")
		fmt.Fprintf(os.Stderr, "\t\t{ImageType==AXIAL}\n")
		fmt.Fprintf(os.Stderr, "\t\t{ImageType[2]==AXIAL}\n")
		fmt.Fprintf(os.Stderr, "\n\tWith '-method dirs_only' the path may end with a '/' instead of a file name.\n")
		fmt.Fprintf(os.Stderr, "\n\tExample:\n")
		fmt.Fprintf(os.Stderr, "\t\tsdcm -method dirs_only -folder \"{PatientID}/{SeriesDescription}/\" (input folder) (output folder)\n")

		fmt.Fprintf(os.Stderr, "\n\033[1mARCHIVE SUPPORT\033[0m\n\tInput and output paths ending with a recognized archive extension\n")
		fmt.Fprintf(os.Stderr, "\tare handled automatically. Supported formats:\n\n")
		fmt.Fprintf(os.Stderr, "\t.zip       ZIP archive\n")
		fmt.Fprintf(os.Stderr, "\t.tar       Plain tar archive\n")
		fmt.Fprintf(os.Stderr, "\t.tar.gz or .tgz    Gzip-compressed tar archive\n")
		fmt.Fprintf(os.Stderr, "\t.tar.bz2 or .tbz2  Bzip2-compressed tar archive\n\n")
		fmt.Fprintf(os.Stderr, "\tExamples:\n")
		fmt.Fprintf(os.Stderr, "\t\tsdcm input.zip output_folder\n")
		fmt.Fprintf(os.Stderr, "\t\tsdcm input_folder output.zip\n")
		fmt.Fprintf(os.Stderr, "\t\tsdcm input.zip output.tar.gz\n")
		fmt.Fprintf(os.Stderr, "\n")

		fmt.Fprintf(os.Stderr, "\n\033[1mOPTIONS\033[0m\n")
		// The defaults should not contain the type of a flag to work with 'compdef _gnu_generic sdcm'.
		MyPrintDefaults(flag.CommandLine)
		fmt.Fprintf(os.Stderr, "\n\033[1mENVIRONMENT\033[0m\n\tThe following environment variables affect the execution of sdcm:\n\n")
		fmt.Fprintf(os.Stderr, "\tSDCM_FOLDER_PATH\n\t\tThe default value for option -folder.\n\n")
		fmt.Fprintf(os.Stderr, "\tLOGFILE\n\t\tIf defined limited logs will be written to this file.\n\n")
		fmt.Fprintf(os.Stderr, "\tSDCM_PROGRESS_SECONDS\n\t\tSeconds between two progress reports if stdout is not a terminal (default 10).\n\n")
		fmt.Fprintf(os.Stderr, "\tNO_COLOR\n\t\tIf defined the live display does not use colors.\n\n")
		fmt.Fprintf(os.Stderr, "\n\033[1mOUTPUT FOR SCRIPTS AND LANGUAGE MODELS\033[0m\n")
		fmt.Fprintf(os.Stderr, "\tIf stdout is a terminal sdcm shows a live display. Otherwise (pipe, redirect, AI agent)\n")
		fmt.Fprintf(os.Stderr, "\tit prints two plain progress lines starting with '[sdcm]' every 10 seconds and a plain text\n")
		fmt.Fprintf(os.Stderr, "\tsummary when done. Use '-summary json' for a complete machine readable summary on stdout\n")
		fmt.Fprintf(os.Stderr, "\t(progress lines then go to stderr), or '-summary json:report.json' to write it to a file.\n")
		fmt.Fprintf(os.Stderr, "\t-quiet prints nothing, except a summary that was requested with -summary.\n\n")
		fmt.Fprintf(os.Stderr, "\tExample:\n")
		fmt.Fprintf(os.Stderr, "\t\tsdcm -summary json -method dirs_only (input folder) (output folder) > summary.json\n\n")
	}

	log.SetFlags(log.LstdFlags | log.Lshortfile | log.Lmicroseconds)
	log.SetOutput(io.Discard /*ioutil.Discard*/)
	if os.Getenv("LOGFILE") != "" {
		logFile, err := os.OpenFile(os.Getenv("LOGFILE"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0666)
		if err != nil {
			log.Println("Unable to create Logger file:", err.Error())
			return
		}
		log.SetOutput(logFile)
	}

	flag.IntVar(&num_workers, "cpus", int(runtime.GOMAXPROCS(0)), "number of worker threads used for processing")
	flag.StringVar(&methodFlag, "method", "copy", "create either symbolic links (faster) or copy files. If dirs_only is used no files are created [copy|link|dirs_only]. With dirs_only the folder path may end with a '/' instead of a file name")
	defaultFolderFormat := "{PatientID}_{PatientName}/{StudyDate}_{StudyTime}/{SeriesNumber}_{SeriesDescription}/{Modality}_{SOPInstanceUID}.dcm"
	flag.StringVar(&outputFolderFlag, "folder", defaultFolderFormat, "specify the requested output folder path\n")
	flag.StringVar(&outputFormatFlag, "format", defaultFolderFormat, "same as -folder\n")
	flag.BoolVar(&verboseFlag, "verbose", false, "print more verbose output")
	flag.BoolVar(&quietFlag, "quiet", false, "do not print anything, except a summary requested with -summary")
	flag.BoolVar(&thoroughFlag, "thorough", false, "do not filter files by extension, process all files (slower)")
	flag.BoolVar(&braveFlag, "brave", false, "write files even if the output folder already exists and it is not empty")
	flag.BoolVar(&debugFlag, "debug", false, "print verbose and add messages for skipped files")
	flag.BoolVar(&versionFlag, "version", false, "print the version number")
	flag.StringVar(&preserveFlag, "preserve", "", "preserves the timestamp if called with '-preserve timestamp'. This option only works together with '-method copy'")
	flag.StringVar(&summaryFlag, "summary", "", "write a summary of the sorted data when done, for scripts and language models [json|text|json:<file>|text:<file>]. Without a file the summary is written to stdout, progress lines then go to stderr. Also works with -quiet")
	flag.Parse()

	if outputFormatFlag != defaultFolderFormat {
		outputFolderFlag = outputFormatFlag
	}

	// allow output folder path to be specified by an environment variable
	if outputFolderFlag == defaultFolderFormat {
		env_folder_path := os.Getenv("SDCM_FOLDER_PATH")
		if len(env_folder_path) > 0 {
			outputFolderFlag = env_folder_path
		}
	}
	// allow the outputFolderFlag to point to a file instead
	outputFolderFlag = translateStringOrFile(outputFolderFlag)

	// in dirs_only mode no files are written, a template that ends with a '/' does not need a file name
	if strings.HasSuffix(outputFolderFlag, "/") {
		if methodFlag == "dirs_only" {
			outputFolderFlag += "{counter}.dcm"
		} else {
			exitGracefully(fmt.Errorf("the -folder/-format path \"%s\" ends with '/', a file name is required unless -method dirs_only is used", outputFolderFlag))
		}
	}

	// try to extract the tags requested in the outputFolderFlag
	dicomTags = []TagReplacementTupel{}
	re := regexp.MustCompile(`{[^{}]*}`)
	matches := re.FindAllString(outputFolderFlag, -1)
	for a := range matches {
		// we could be counter here, ignore and add later
		if matches[a] == "{counter}" {
			continue
		}
		// placeholders: {<tag>}, {<tag>[<index>]}, {<tag>==<regexp>}, {<tag>[<index>]==<regexp>}
		// where <tag> is a keyword (PatientID) or group,element (0010,0020)
		tu, err := parsePlaceholder(matches[a])
		if errors.Is(err, errUnknownTag) {
			log.Printf("Warning, unknown DICOM tag with name \"%s\", cannot be used as a path variable, (%s)\n", matches[a], err)
			fmt.Fprintf(os.Stderr, "Warning, unknown DICOM tag with name \"%s\", cannot be used as a path variable, (%s)\n", matches[a], err)
			continue
		} else if err != nil {
			exitGracefully(err)
		}
		dicomTags = append(dicomTags, tu)
	}

	if debugFlag {
		quietFlag = false
	}

	summaryFormat, summaryFile, err := parseSummaryFlag(summaryFlag)
	if err != nil {
		exitGracefully(err)
	}
	// live display on a terminal, plain progress lines and a text summary otherwise
	liveMode := !quietFlag && IsTerminal(os.Stdout)
	plainMode := !quietFlag && !liveMode
	summaryToStdout := summaryFormat != "" && summaryFile == ""
	plainTextSummary := plainMode && !summaryToStdout
	statsEnabled = liveMode || plainMode || summaryFormat != ""
	// progress lines go to stderr if stdout is used for the requested summary
	var progressOut io.Writer = os.Stdout
	if summaryToStdout {
		progressOut = os.Stderr
	}

	if versionFlag {
		timeThen := time.Now()
		setTime := false
		if compileDate != "" {
			layout := ".20060102.150405"
			t, err := time.Parse(layout, compileDate)
			if err == nil {
				timeThen = t
				setTime = true
			}
		}

		fmt.Printf("sdcm version %s%s", version, compileDate)
		if setTime {
			fmt.Printf(" build %.0f days ago\n", math.Round(time.Since(timeThen).Hours()/24))
		} else {
			fmt.Println()
		}
		os.Exit(0)
	}

	// check preserveFlag
	preserve = make(map[string]bool, 0)
	if preserveFlag != "" {
		if methodFlag != "copy" {
			fmt.Fprintln(os.Stderr, "warning: preserve is only supported for method 'copy'")
		}
		// allowed modes are timestamp
		pieces := strings.Split(preserveFlag, ",")
		for a := range pieces {
			//fmt.Printf("preserve request %s\n", pieces[a])
			if pieces[a] == "timestamp" {
				preserve[pieces[a]] = true
			} else {
				exitGracefully(fmt.Errorf("unknown preserve \"%s\"", pieces[a]))
			}
		}
	}

	//own_name = os.Args[0]

	if len(os.Args) < 3 {
		//flag.Usage()
		fmt.Fprintln(os.Stderr, "SDCM - sort DICOM files into folders\nUSAGE: sdcm (input folder | archive) [(input folder | archive) ...] (output folder | archive)")
		os.Exit(-1)
	}
	var input []string
	pos_args := flag.Args()
	for i := range pos_args[:len(pos_args)-1] {
		in, err := filepath.Abs(pos_args[i])
		if err != nil {
			exitGracefully(fmt.Errorf("input path \"%s\" could not be resolved", pos_args[i]))
		}
		if _, err = os.Stat(in); os.IsNotExist(err) {
			exitGracefully(fmt.Errorf("input path \"%s\" could not be found", pos_args[i]))
		}
		input = append(input, in)
	}
	// output is a global variable
	output, _ = filepath.Abs(pos_args[len(pos_args)-1])

	// we will error out of the output path already exists and is not empty
	if _, err := os.Stat(output); err == nil {
		isEmpty, _ := IsEmpty(output)
		if !isEmpty && !braveFlag {
			exitGracefully(fmt.Errorf("output path %s already exists, cowardly refusing to continue. Clear its contents, specify a new directory, or be -brave", pos_args[len(pos_args)-1]))
		}
	}

	// The hierarchical folder structure can contain paths that reach outside
	// of the output folder (using ../).
	// TODO: there are placeholders in the output folder path that will be replaced by DICOM tag values.
	// Make sure that such a replacement cannot leave the output folder. For example, if the user
	// specifies {PatientName} and the patient name is ../../../../tmp, then the output folder will be outside of the output folder.
	clean_folder_path := filepath.Clean(output + "/" + outputFolderFlag)
	// is clean_folder_path a subfolder of output?
	// compare with a trailing separator so that "/tmp/bbb2" is not accepted as a subfolder of "/tmp/bbb"
	outputFolderPrefix := output
	if !strings.HasSuffix(outputFolderPrefix, string(filepath.Separator)) {
		outputFolderPrefix += string(filepath.Separator)
	}
	if clean_folder_path != output && !strings.HasPrefix(clean_folder_path, outputFolderPrefix) {
		exitGracefully(fmt.Errorf("operation not allowed, the output folder path \"%s\" (generated using the option -folder/-format) is not a subfolder of the output folder \"%s\", please check your -folder/-format setting", clean_folder_path, output))
	}

	if isArchiveFile(output) {
		if methodFlag == "link" {
			// if methodFlag is "link" we cannot write into an archive file. Instead revert back to "copy" and warn the user.
			fmt.Fprintf(os.Stderr, "Warning: method \"link\" is not supported when writing to an archive. Reverting to \"copy\"\n")
			methodFlag = "copy"
		}
	}

	// check num_workers
	if num_workers < 1 {
		num_workers = 1
	}

	if liveMode {
		fmt.Printf("Parse %v ...\n", input)
	} else if plainMode {
		fmt.Fprintf(progressOut, "%ssorting %d input(s) into %s (method %s); progress every %s, a summary follows when done\n",
			progressPrefix, len(input), output, methodFlag, progressInterval())
	}

	// statistics are collected from fileStatsChan, the live display redraws every
	// 250ms, the progress lines are written every progressInterval
	stopDisplay := make(chan struct{})
	displayFinished := make(chan struct{})
	collectorFinished := make(chan struct{})
	startTime = time.Now()
	if statsEnabled {
		go collectStats(collectorFinished)
	}
	if liveMode {
		startLiveDisplay(stopDisplay, displayFinished)
	} else if plainMode {
		startProgress(progressOut, progressInterval(), stopDisplay, displayFinished)
	}

	// all the work is done here
	numFiles := sort_dicoms(input, pos_args[len(pos_args)-1])

	if statsEnabled {
		close(fileStatsChan) // no more statistics, wait for the collector
		<-collectorFinished
	}
	if liveMode || plainMode { // draw the final frame or the final progress line
		close(stopDisplay)
		<-displayFinished
	}

	if liveMode {
		sizeStr := ""
		if methodFlag != "link" {
			sizeStr = fmt.Sprintf("[%s]", FormatFileSize(float64(bytesWritten), 1000.0)) // need MB not MiB
		}
		fmt.Printf("\033[2Kdone in %s %s\n", time.Since(startTime).Round(time.Millisecond), sizeStr)
	}

	if liveMode {
		s := "s"
		if numFiles == 1 {
			s = ""
		}
		fmt_local.Printf("\033[2K✓ sorted %d file%s [%d non-DICOM files ignored or filtered]\n", numFiles, s, counterError)
	}

	// the plain text summary if stdout is not a terminal, and the summary requested with -summary
	if plainTextSummary || summaryFormat != "" {
		sum := newSummary(input, output, "done")
		if plainTextSummary {
			fmt.Println()
			if err := sum.writeText(os.Stdout); err != nil {
				exitGracefully(err)
			}
		}
		if summaryFormat != "" {
			if err := writeSummary(sum, summaryFormat, summaryFile); err != nil {
				exitGracefully(err)
			}
		}
	}
}
