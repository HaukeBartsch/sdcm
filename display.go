// Code written 2024 by Hauke Bartsch.
// Use of this source code is governed by the GNU General Public License
// version 3 (GPLv3) that can be found in the LICENSE file.

// Live terminal display shown while sdcm sorts files. Statistics are collected
// only if they are shown (live display, progress lines or -summary).

package main

import (
	"fmt"
	"math"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/suyashkumar/dicom"
	"github.com/suyashkumar/dicom/pkg/tag"
	"golang.org/x/term"
)

// ---------------------------------------------------------------------------
// counters updated from the worker goroutines
// ---------------------------------------------------------------------------

var (
	skipExtension     int32 // files ignored because of their file extension
	skipUnreadable    int32 // files that could not be parsed as DICOM
	skipDICOMDIR      int32 // DICOMDIR files
	skipFilter        int32 // files removed by a {Tag==regexp} filter
	skipOutside       int32 // files reached through a symlink that points outside the input folder
	skipBrokenLink    int32 // symlinks whose target does not exist
	renamedDuplicates int32 // output file name existed already and got a _001 suffix
	emptyTagFiles     int32 // output path contained an empty tag value that was replaced by ___
	activeWorkers     int32 // number of workers currently processing a file
	workerBusyNanos   int64 // accumulated time workers spent processing files
)

// countSkip increments the counter for a skip reason together with the total
// counterError and returns the new total.
func countSkip(reason *int32) int32 {
	atomic.AddInt32(reason, 1)
	return atomic.AddInt32(&counterError, 1)
}

// ---------------------------------------------------------------------------
// per-file statistics, aggregated by a single collector goroutine
// ---------------------------------------------------------------------------

// fileStat is the information about one sorted file that is used for the display.
type fileStat struct {
	PatientID         string
	StudyInstanceUID  string
	SeriesInstanceUID string
	StudyDate         string
	StudyTime         string
	PatientBirthDate  string
	PatientSex        string
	PregnancyStatus   string
	PatientAge        string
	PatientWeight     string
	Manufacturer      string
	ModelName         string
	Modality          string
	Bytes             int64     // size of the input file
	PixelSpacing      []float64 // in-plane pixel size in mm (row, column)
	SliceThickness    []float64 // slice thickness in mm
	BodyPartExamined  string
	TrialTags         []trialTag // elements of group 0x0012 (clinical trial and de-identification)
}

// trialTag is one element of group 0x0012 found in a file.
type trialTag struct {
	Element  uint16
	Value    string
	Sequence bool
}

// fileStatsChan transports fileStat entries from the workers to the collector
var fileStatsChan = make(chan fileStat, 10000)

// seriesSizeBuckets are the upper limits of the images-per-series histogram bins
var seriesSizeBuckets = []int{1, 3, 20, 100, 500, math.MaxInt}
var seriesSizeLabels = []string{"1", "2-3", "4-20", "21-100", "101-500", ">500"}

func seriesSizeBucket(n int) int {
	for i, limit := range seriesSizeBuckets {
		if n <= limit {
			return i
		}
	}
	return len(seriesSizeBuckets) - 1
}

type scanStats struct {
	mu             sync.Mutex
	patients       map[string]struct{}
	studies        map[string]struct{}
	seriesFiles    map[string]int                 // number of files per series
	seriesModality map[string]string              // modality of the first file of a series
	modSeries      map[string]int                 // number of series per modality
	devName        map[string]string              // display name per device key (first spelling seen)
	devMaker       map[string]string              // manufacturer per device key (first spelling seen)
	devModel       map[string]string              // model name per device key (first spelling seen)
	devSeries      map[string]int                 // number of series per device
	devFiles       map[string]int                 // number of files per device
	modFiles       map[string]int                 // number of files per modality
	modBytes       map[string]int64               // input bytes per modality
	modPixel       map[string]*valueStat          // pixel size per modality
	modSlice       map[string]*valueStat          // slice thickness per modality
	sizeBuckets    []int                          // number of series per seriesSizeBuckets bin
	studyDates     dateHist                       // StudyDate per study
	studyHours     []int                          // studies per hour of the day of StudyTime (0-23)
	timeMissing    int                            // studies without StudyTime
	timeOdd        int                            // studies with an unparsable StudyTime
	ages           map[int]int                    // studies per patient age in years at the time of the study
	ageMissing     int                            // studies without PatientAge and without both dates
	ageOdd         int                            // studies with an age above maxAge or below 0
	weights        map[int]int                    // studies per patient weight in kg (rounded)
	weightMissing  int                            // studies without PatientWeight (or 0)
	weightOdd      int                            // studies with a weight above maxWeight or unparsable
	sex            map[string]int                 // patients per PatientSex (M, F, O, "" unknown)
	pregnancy      map[string]int                 // studies per PregnancyStatus (1-4, "" not recorded)
	bodyPart       map[string]int                 // series per BodyPartExamined ("" not recorded)
	trialSeries    map[uint16]int                 // series that have a group 0x0012 element, by element
	trialValues    map[uint16]map[string]struct{} // distinct non-empty values per 0x0012 element (up to maxTrialValues)
	trialSequence  map[uint16]bool                // the 0x0012 element is a sequence
}

// maxTrialValues limits the number of distinct values stored per 0x0012 element,
// subject IDs can have one value per patient.
const maxTrialValues = 1000

var stats = newScanStats()

// valueStat keeps a histogram of values in mm to compute median, min and max.
// Values are binned to 0.0001 mm, pixel sizes and slice thicknesses only take a
// small number of distinct values, so the histogram stays small.
type valueStat struct {
	n        int
	min, max float64
	hist     map[int64]int
}

const valueStatResolution = 10000.0 // bins per mm

func (p *valueStat) add(v float64) {
	if p.n == 0 {
		p.min, p.max = v, v
		p.hist = map[int64]int{}
	}
	p.n++
	p.min = math.Min(p.min, v)
	p.max = math.Max(p.max, v)
	p.hist[int64(math.Round(v*valueStatResolution))]++
}

// median returns the (lower) median of all values.
func (p *valueStat) median() float64 {
	keys := make([]int64, 0, len(p.hist))
	for k := range p.hist {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	half := (p.n + 1) / 2
	seen := 0
	for _, k := range keys {
		seen += p.hist[k]
		if seen >= half {
			return float64(k) / valueStatResolution
		}
	}
	return p.max
}

// formatMM prints a size with enough digits for sub-millimeter values.
func formatMM(v float64) string {
	if v < 0.1 {
		return strconv.FormatFloat(v, 'f', 3, 64)
	}
	return strconv.FormatFloat(v, 'f', 2, 64)
}

// format returns "<name> 0.71 (0.49–0.98) mm" with the median and the range,
// or "<name> 0.49 mm" if all values are the same.
func (p *valueStat) format(name string) string {
	if p == nil || p.n == 0 {
		return ""
	}
	if formatMM(p.min) == formatMM(p.max) {
		return name + " " + formatMM(p.min) + " mm"
	}
	return name + " " + formatMM(p.median()) + " (" + formatMM(p.min) + "–" + formatMM(p.max) + ") mm"
}

// decimalValues returns the positive numbers of the first of the tags that exists.
func decimalValues(ds dicom.Dataset, tags ...tag.Tag) []float64 {
	for _, t := range tags {
		el, err := ds.FindElementByTag(t)
		if err != nil {
			continue
		}
		var res []float64
		for _, s := range valueToStrings(el.Value) {
			for _, part := range strings.Split(s, "\\") {
				if v, err := strconv.ParseFloat(strings.TrimSpace(part), 64); err == nil && v > 0 && !math.IsInf(v, 0) {
					res = append(res, v)
				}
			}
		}
		if len(res) > 0 {
			return res
		}
	}
	return nil
}

func newScanStats() *scanStats {
	return &scanStats{
		patients:       map[string]struct{}{},
		studies:        map[string]struct{}{},
		seriesFiles:    map[string]int{},
		seriesModality: map[string]string{},
		modSeries:      map[string]int{},
		devName:        map[string]string{},
		devMaker:       map[string]string{},
		devModel:       map[string]string{},
		devSeries:      map[string]int{},
		devFiles:       map[string]int{},
		modFiles:       map[string]int{},
		modBytes:       map[string]int64{},
		modPixel:       map[string]*valueStat{},
		modSlice:       map[string]*valueStat{},
		sizeBuckets:    make([]int, len(seriesSizeBuckets)),
		studyDates:     dateHist{buckets: map[int]int{}, minYear: 1980},
		studyHours:     make([]int, 24),
		ages:           map[int]int{},
		weights:        map[int]int{},
		sex:            map[string]int{},
		pregnancy:      map[string]int{},
		bodyPart:       map[string]int{},
		trialSeries:    map[uint16]int{},
		trialValues:    map[uint16]map[string]struct{}{},
		trialSequence:  map[uint16]bool{},
	}
}

// parseStudyDate returns year and month (0 if unknown) of a DICOM date (YYYYMMDD,
// older files also use YYYY.MM.DD). ok is false for an empty or unparsable date.
func parseStudyDate(s string) (year int, month int, ok bool) {
	digits := strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, s)
	if len(digits) < 4 {
		return 0, 0, false
	}
	year, _ = strconv.Atoi(digits[:4])
	if len(digits) >= 6 {
		month, _ = strconv.Atoi(digits[4:6])
		if month < 1 || month > 12 {
			month = 0
		}
	}
	return year, month, true
}

// parseStudyHour returns the hour of a DICOM time (HHMMSS.FFFFFF, HHMM, HH
// or the older HH:MM:SS).
func parseStudyHour(s string) (int, bool) {
	s = strings.TrimSpace(s)
	if len(s) < 2 {
		return 0, false
	}
	h, err := strconv.Atoi(s[:2])
	if err != nil || h < 0 || h > 23 {
		return 0, false
	}
	return h, true
}

const maxAge = 120 // older patients are counted as implausible

const maxWeight = 400 // heavier patients (in kg) are counted as implausible

// patientWeight returns PatientWeight (DS, in kg) rounded to whole kg. An empty
// or zero weight is treated as missing, a negative or unparsable one is
// reported as implausible by returning a value above maxWeight.
func patientWeight(ws string) (int, bool) {
	ws = strings.TrimSpace(ws)
	if ws == "" {
		return 0, false
	}
	w, err := strconv.ParseFloat(ws, 64)
	if err != nil || math.IsNaN(w) || math.IsInf(w, 0) || w < 0 {
		return maxWeight + 1, true
	}
	if w == 0 { // many systems write 0 if the weight is not known
		return 0, false
	}
	return max(int(math.Round(w)), 1), true
}

// patientAge returns the age in years at the time of the study. PatientAge
// (nnnD, nnnW, nnnM or nnnY) is used if present, otherwise the age is
// computed from the birth date and the study date.
func patientAge(as string, birthDate string, studyDate string) (int, bool) {
	as = strings.ToUpper(strings.TrimSpace(as))
	if len(as) >= 2 {
		if n, err := strconv.Atoi(as[:len(as)-1]); err == nil {
			switch as[len(as)-1] {
			case 'Y':
				return n, true
			case 'M':
				return n / 12, true
			case 'W':
				return n / 52, true
			case 'D':
				return n / 365, true
			}
		}
	}
	birth, err1 := time.Parse("20060102", strings.TrimSpace(birthDate))
	study, err2 := time.Parse("20060102", strings.TrimSpace(studyDate))
	if err1 != nil || err2 != nil {
		return 0, false
	}
	age := study.Year() - birth.Year()
	if study.Month() < birth.Month() || (study.Month() == birth.Month() && study.Day() < birth.Day()) {
		age-- // birthday not reached yet in the year of the study
	}
	return age, true
}

// dateHist counts dates per year*100+month (month 0 if unknown). Dates before
// minYear or in the future are counted as implausible so that they do not
// stretch the time axis.
type dateHist struct {
	buckets map[int]int
	missing int // empty date
	odd     int // unparsable or implausible date
	minYear int
}

func (h *dateHist) add(date string) {
	if strings.TrimSpace(date) == "" {
		h.missing++
	} else if y, m, ok := parseStudyDate(date); !ok || y < h.minYear || y > time.Now().Year() {
		h.odd++
	} else {
		h.buckets[y*100+m]++
	}
}

func (s *scanStats) add(f fileStat) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.patients[f.PatientID]; !ok { // demographics are counted once per patient
		s.patients[f.PatientID] = struct{}{}
		switch f.PatientSex {
		case "M", "F", "O":
			s.sex[f.PatientSex]++
		default:
			s.sex[""]++
		}
	}
	if _, ok := s.studies[f.StudyInstanceUID]; !ok { // pregnancy status can change between studies
		s.studies[f.StudyInstanceUID] = struct{}{}
		s.studyDates.add(f.StudyDate)
		if strings.TrimSpace(f.StudyTime) == "" {
			s.timeMissing++
		} else if h, ok := parseStudyHour(f.StudyTime); !ok {
			s.timeOdd++
		} else {
			s.studyHours[h]++
		}
		if age, ok := patientAge(f.PatientAge, f.PatientBirthDate, f.StudyDate); !ok {
			s.ageMissing++
		} else if age < 0 || age > maxAge {
			s.ageOdd++
		} else {
			s.ages[age]++
		}
		if w, ok := patientWeight(f.PatientWeight); !ok {
			s.weightMissing++
		} else if w > maxWeight {
			s.weightOdd++
		} else {
			s.weights[w]++
		}
		switch f.PregnancyStatus {
		case "1", "2", "3", "4":
			s.pregnancy[f.PregnancyStatus]++
		default:
			s.pregnancy[""]++
		}
	}
	modality, ok := s.seriesModality[f.SeriesInstanceUID]
	if !ok { // assumption is that every series has a unique modality
		modality = f.Modality
		s.seriesModality[f.SeriesInstanceUID] = modality
		s.modSeries[modality]++
		// body part and clinical trial tags are counted for the first file of a series
		s.bodyPart[f.BodyPartExamined]++
		for _, t := range f.TrialTags {
			s.trialSeries[t.Element]++
			if t.Sequence {
				s.trialSequence[t.Element] = true
				continue
			}
			vals, ok := s.trialValues[t.Element]
			if !ok {
				vals = map[string]struct{}{}
				s.trialValues[t.Element] = vals
			}
			if t.Value != "" && len(vals) < maxTrialValues {
				vals[t.Value] = struct{}{}
			}
		}
	}
	// devices, the key ignores case so that "SIEMENS" and "Siemens" are counted together
	manufacturer := shortManufacturer(f.Manufacturer)
	dev := strings.ToUpper(manufacturer) + "|" + strings.ToUpper(f.ModelName)
	if _, ok := s.devName[dev]; !ok {
		name := strings.TrimSpace(manufacturer + " " + f.ModelName)
		if name == "" {
			name = "(no manufacturer)"
		}
		s.devName[dev] = name
		s.devMaker[dev] = strings.TrimSpace(f.Manufacturer)
		s.devModel[dev] = strings.TrimSpace(f.ModelName)
	}
	if !ok { // first file of this series
		s.devSeries[dev]++
	}
	s.devFiles[dev]++
	n := s.seriesFiles[f.SeriesInstanceUID]
	if n > 0 {
		s.sizeBuckets[seriesSizeBucket(n)]--
	}
	s.seriesFiles[f.SeriesInstanceUID] = n + 1
	s.sizeBuckets[seriesSizeBucket(n+1)]++
	s.modFiles[modality]++
	s.modBytes[modality] += f.Bytes
	addValues(s.modPixel, modality, f.PixelSpacing)
	addValues(s.modSlice, modality, f.SliceThickness)
}

func addValues(m map[string]*valueStat, key string, values []float64) {
	if len(values) == 0 {
		return
	}
	v, ok := m[key]
	if !ok {
		v = &valueStat{}
		m[key] = v
	}
	for _, x := range values {
		v.add(x)
	}
}

// collectStats reads fileStatsChan until it is closed.
func collectStats(done chan<- struct{}) {
	for f := range fileStatsChan {
		stats.add(f)
	}
	close(done)
}

// firstString returns the first value of a tag or "" if the tag does not exist.
func firstString(ds dicom.Dataset, t tag.Tag) string {
	el, err := ds.FindElementByTag(t)
	if err != nil {
		return ""
	}
	if vs := valueToStrings(el.Value); len(vs) > 0 {
		return strings.TrimRight(strings.TrimSpace(vs[0]), "\x00")
	}
	return ""
}

func newFileStat(ds dicom.Dataset) fileStat {
	return fileStat{
		PatientID:         firstString(ds, tag.PatientID),
		StudyInstanceUID:  firstString(ds, tag.StudyInstanceUID),
		SeriesInstanceUID: firstString(ds, tag.SeriesInstanceUID),
		StudyDate:         firstString(ds, tag.StudyDate),
		StudyTime:         firstString(ds, tag.StudyTime),
		PatientBirthDate:  firstString(ds, tag.PatientBirthDate),
		PatientSex:        strings.ToUpper(firstString(ds, tag.PatientSex)),
		PregnancyStatus:   firstString(ds, tag.PregnancyStatus),
		PatientAge:        firstString(ds, tag.PatientAge),
		PatientWeight:     firstString(ds, tag.PatientWeight),
		Manufacturer:      firstString(ds, tag.Manufacturer),
		ModelName:         firstString(ds, tag.ManufacturerModelName),
		Modality:          firstString(ds, tag.Modality),
		// projection images (CR, DX, MG) often only have ImagerPixelSpacing
		PixelSpacing:     decimalValues(ds, tag.PixelSpacing, tag.ImagerPixelSpacing),
		SliceThickness:   decimalValues(ds, tag.SliceThickness),
		BodyPartExamined: strings.ToUpper(firstString(ds, tag.BodyPartExamined)),
		TrialTags:        trialTags(ds),
	}
}

// trialTags returns the elements of group 0x0012 (clinical trial and
// de-identification) in the top level of the dataset.
func trialTags(ds dicom.Dataset) []trialTag {
	var res []trialTag
	for _, el := range ds.Elements {
		if el.Tag.Group != 0x0012 {
			continue
		}
		if el.Value.ValueType() == dicom.Sequences {
			res = append(res, trialTag{Element: el.Tag.Element, Sequence: true})
			continue
		}
		v := ""
		if vs := valueToStrings(el.Value); len(vs) > 0 {
			v = strings.TrimRight(strings.TrimSpace(strings.Join(vs, "\\")), "\x00")
		}
		res = append(res, trialTag{Element: el.Tag.Element, Value: v})
	}
	return res
}

// ---------------------------------------------------------------------------
// drawing helpers
// ---------------------------------------------------------------------------

var noColor = os.Getenv("NO_COLOR") != ""

// paint wraps s in an SGR color sequence, unless NO_COLOR is set.
func paint(code string, s string) string {
	if noColor || code == "" {
		return s
	}
	return "\033[" + code + "m" + s + "\033[0m"
}

var ansiRegex = regexp.MustCompile(`\033\[[0-9;?]*[A-Za-z]`)

// visibleLen is the number of terminal cells used by s (ignoring color sequences).
func visibleLen(s string) int {
	return utf8.RuneCountInString(ansiRegex.ReplaceAllString(s, ""))
}

// truncateVisible cuts s after width visible characters, keeping color sequences intact.
func truncateVisible(s string, width int) string {
	if visibleLen(s) <= width {
		return s
	}
	var b strings.Builder
	n := 0
	for i := 0; i < len(s); {
		if loc := ansiRegex.FindStringIndex(s[i:]); loc != nil && loc[0] == 0 {
			b.WriteString(s[i : i+loc[1]])
			i += loc[1]
			continue
		}
		if n >= width-1 {
			break
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		b.WriteRune(r)
		i += size
		n++
	}
	b.WriteString("…")
	if !noColor {
		b.WriteString("\033[0m")
	}
	return b.String()
}

func padRight(s string, width int) string {
	if n := visibleLen(s); n < width {
		return s + strings.Repeat(" ", width-n)
	}
	return s
}

func padLeft(s string, width int) string {
	if n := visibleLen(s); n < width {
		return strings.Repeat(" ", width-n) + s
	}
	return s
}

var hEighths = []string{"", "▏", "▎", "▍", "▌", "▋", "▊", "▉"}
var vLevels = []string{" ", "▁", "▂", "▃", "▄", "▅", "▆", "▇", "█"}

// hbar returns a horizontal bar of exactly width cells, filled to v/max using eighth blocks.
func hbar(v, max float64, width int) string {
	if width <= 0 {
		return ""
	}
	units := 0
	if max > 0 {
		units = int(math.Round(v / max * float64(width*8)))
	}
	if v > 0 && units == 0 {
		units = 1 // never hide a non-zero value
	}
	if units > width*8 {
		units = width * 8
	}
	s := strings.Repeat("█", units/8) + hEighths[units%8]
	return padRight(s, width)
}

// vblock returns one block character for v/max, non-zero values are at least ▁.
func vblock(v, max float64) string {
	if v <= 0 || max <= 0 {
		return " "
	}
	l := int(math.Round(v / max * 8))
	if l < 1 {
		l = 1
	}
	if l > 8 {
		l = 8
	}
	return vLevels[l]
}

// stackedBar splits width cells between the values (largest remainder method),
// every non-zero value gets at least one cell.
func stackedBar(values []int, colors []string, width int) string {
	total := 0
	for _, v := range values {
		total += v
	}
	if total == 0 || width <= 0 {
		return strings.Repeat(" ", max(width, 0))
	}
	cells := make([]int, len(values))
	rem := make([]float64, len(values))
	used := 0
	for i, v := range values {
		exact := float64(v) / float64(total) * float64(width)
		cells[i] = int(exact)
		if v > 0 && cells[i] == 0 {
			cells[i] = 1
			exact = 1
		}
		rem[i] = exact - float64(cells[i])
		used += cells[i]
	}
	for used < width {
		best := -1
		for i := range values {
			if values[i] > 0 && (best < 0 || rem[i] > rem[best]) {
				best = i
			}
		}
		cells[best]++
		rem[best] = -1
		used++
	}
	for used > width { // too many minimum cells, take from the largest
		big := 0
		for i := range cells {
			if cells[i] > cells[big] {
				big = i
			}
		}
		cells[big]--
		used--
	}
	var b strings.Builder
	for i := range values {
		b.WriteString(paint(colors[i%len(colors)], strings.Repeat(segmentGlyph(i), cells[i])))
	}
	return b.String()
}

// segmentGlyph is the fill character of segment i in a stacked bar, without
// colors the segments are distinguished by their shading.
func segmentGlyph(i int) string {
	if noColor {
		return []string{"█", "▓", "▒", "░"}[i%4]
	}
	return "█"
}

// legendMark is the legend symbol for segment i of a stacked bar.
func legendMark(i int, color string) string {
	if noColor {
		return segmentGlyph(i)
	}
	return paint(color, "■")
}

var modalityColors = map[string]string{
	"CT": "36", "MR": "34", "PT": "35", "NM": "95", "US": "32", "XA": "33", "RF": "33",
	"CR": "37", "DX": "37", "MG": "96", "OT": "90", "SR": "90", "PR": "90", "KO": "90",
	"SEG": "93", "RTSTRUCT": "91", "RTPLAN": "91", "RTDOSE": "91", "RTIMAGE": "91", "REG": "90",
}
var fallbackColors = []string{"94", "92", "93", "95", "96", "91"}

func modalityColor(m string, i int) string {
	if c, ok := modalityColors[m]; ok {
		return c
	}
	return fallbackColors[i%len(fallbackColors)]
}

// ---------------------------------------------------------------------------
// the live display
// ---------------------------------------------------------------------------

const rateHistory = 120 // number of samples kept for the throughput sparkline

type liveDisplay struct {
	prevLines   int
	lastTime    time.Time
	lastCounter int32
	lastBusy    int64
	rates       []float64 // files per second, one entry per tick
	peakRate    float64
	utilization float64 // smoothed worker utilization 0..1
}

func terminalSize() (width int, height int) {
	w, h, err := term.GetSize(int(os.Stdout.Fd()))
	if err != nil || w <= 0 {
		return 100, 40
	}
	return w, h
}

// sample records throughput and worker utilization since the last call.
func (d *liveDisplay) sample() {
	now := time.Now()
	c := atomic.LoadInt32(&counter)
	busy := atomic.LoadInt64(&workerBusyNanos)
	if d.lastTime.IsZero() {
		d.lastTime, d.lastCounter, d.lastBusy = startTime, 0, 0
	}
	dt := now.Sub(d.lastTime).Seconds()
	if dt <= 0 {
		return
	}
	rate := float64(c-d.lastCounter) / dt
	d.rates = append(d.rates, rate)
	if len(d.rates) > rateHistory {
		d.rates = d.rates[len(d.rates)-rateHistory:]
	}
	if rate > d.peakRate {
		d.peakRate = rate
	}
	util := float64(busy-d.lastBusy) / 1e9 / dt / float64(max(num_workers, 1))
	util = math.Min(math.Max(util, 0), 1)
	d.utilization = 0.7*d.utilization + 0.3*util
	d.lastTime, d.lastCounter, d.lastBusy = now, c, busy
}

// panel is a group of lines, panels with a lower priority are dropped first if the terminal is too small.
type panel struct {
	priority int
	lines    []string
	// optional rows that are shown only if the terminal has lines to spare,
	// rows that do not fit are summarized by more(number of hidden rows)
	extra []string
	more  func(hidden int) string
	// optional, if set it replaces lines/extra: build returns the lines of the
	// panel using up to spare lines more than len(lines), and the number used
	build func(spare int) (lines []string, used int)
}

// minLines is the height of the panel without extra rows (plus one summary line).
func (p panel) minLines() int {
	if p.build != nil {
		return len(p.lines)
	}
	if len(p.extra) > 0 {
		return len(p.lines) + 1
	}
	return len(p.lines)
}

// expand returns the lines of the panel using up to spare lines more than minLines.
func (p panel) expand(spare int) (lines []string, used int) {
	if p.build != nil {
		return p.build(spare)
	}
	lines = p.lines
	switch {
	case len(p.extra) == 0:
		return lines, 0
	case spare+1 >= len(p.extra): // everything fits, the summary line is used for a row
		return append(lines, p.extra...), len(p.extra) - 1
	default:
		hidden := len(p.extra) - spare
		lines = append(lines, p.extra[:spare]...)
		return append(lines, p.more(hidden)), spare
	}
}

// finalLines is the number of lines printed after the final frame ("done in"
// and "sorted"). They are kept empty below every live frame, so that the screen
// does not scroll when they are printed.
const finalLines = 2

// draw renders one frame, it overwrites the previous frame.
func (d *liveDisplay) draw(final bool) {
	width, height := terminalSize()
	width-- // never write into the last column, some terminals wrap early
	panels := d.panels(width, final)

	maxLines := height - 2 - finalLines
	total := func() int {
		n := 0
		for _, p := range panels {
			n += p.minLines()
		}
		return n
	}
	for total() > maxLines && len(panels) > 1 {
		lowest := 1 // panel 0 is the status line and is always kept
		for i := range panels {
			if panels[i].priority < panels[lowest].priority {
				lowest = i
			}
		}
		panels = append(panels[:lowest], panels[lowest+1:]...)
	}

	var b strings.Builder
	if d.prevLines > 0 {
		fmt.Fprintf(&b, "\033[%dF", d.prevLines)
	}
	spare := max(maxLines-total(), 0) // lines left for the extra rows of panels
	lines := 0
	for _, p := range panels {
		pl, used := p.expand(spare)
		spare -= used
		for _, l := range pl {
			if lines >= maxLines && maxLines > 0 {
				break
			}
			b.WriteString("\033[2K")
			b.WriteString(truncateVisible(l, width))
			b.WriteString("\n")
			lines++
		}
	}
	if !final { // empty lines for the final "done in" and "sorted" lines
		for i := 0; i < finalLines; i++ {
			b.WriteString("\033[2K\n")
			lines++
		}
	}
	b.WriteString("\033[J") // clear what is left of the previous, longer frame
	os.Stdout.WriteString(b.String())
	d.prevLines = lines
}

const labelWidth = 15 // width of the panel labels on the left

func label(s string) string {
	return paint("1", padRight(" "+s, labelWidth))
}

func (d *liveDisplay) panels(width int, final bool) []panel {
	s := stats
	s.mu.Lock()
	defer s.mu.Unlock()

	var panels []panel
	numFiles := atomic.LoadInt32(&counter)
	skipped := atomic.LoadInt32(&counterError)

	// --- status line
	icon := spinner[spinner_c%len(spinner)]
	if final {
		icon = "✓ "
	}
	parts := []string{paint("94;1", icon+fmt_local.Sprintf("%d files", numFiles))}
	if methodFlag != "link" && methodFlag != "dirs_only" {
		parts = append(parts, FormatFileSize(float64(atomic.LoadInt64(&bytesWritten)), 1024.0))
	}
	elapsed := time.Since(startTime).Seconds()
	if elapsed > 0 {
		parts = append(parts, fmt_local.Sprintf("%.0f files/s", float64(numFiles)/elapsed))
	}
	parts = append(parts,
		fmt_local.Sprintf("%d patients", len(s.patients)),
		fmt_local.Sprintf("%d studies", len(s.studies)),
		fmt_local.Sprintf("%d series", len(s.seriesFiles)))
	if skipped > 0 {
		parts = append(parts, paint("33", fmt_local.Sprintf("%d skipped", skipped)))
	}
	panels = append(panels, panel{priority: 100, lines: []string{strings.Join(parts, paint("90", " · "))}})

	// --- throughput sparkline
	if len(d.rates) > 0 {
		cur := 0.0
		n := min(4, len(d.rates))
		for _, r := range d.rates[len(d.rates)-n:] {
			cur += r
		}
		cur /= float64(n)
		suffix := fmt_local.Sprintf(" %.0f/s  peak %.0f/s", cur, d.peakRate)
		w := max(width-labelWidth-visibleLen(suffix), 4)
		rates := d.rates
		if len(rates) > w {
			rates = rates[len(rates)-w:]
		}
		maxRate := 0.0
		for _, r := range rates {
			maxRate = math.Max(maxRate, r)
		}
		var sb strings.Builder
		for _, r := range rates {
			sb.WriteString(vblock(r, maxRate))
		}
		panels = append(panels, panel{priority: 60, lines: []string{label("Throughput") + paint("36", sb.String()) + paint("90", suffix)}})
	}

	// --- worker activity, the final frame shows the average over the whole run
	if final {
		busy := float64(atomic.LoadInt64(&workerBusyNanos)) / 1e9
		avg := 0.0
		if elapsed > 0 {
			avg = math.Min(busy/elapsed/float64(max(num_workers, 1)), 1)
		}
		info := fmt.Sprintf("%d workers, %.0f%% busy on average", num_workers, avg*100)
		panels = append(panels, panel{priority: 40, lines: []string{label("Workers") + paint("90", info)}})
	} else {
		cells := min(num_workers, max(width-labelWidth-14, 4), 64)
		active := int(atomic.LoadInt32(&activeWorkers))
		on := int(math.Round(float64(active) / float64(max(num_workers, 1)) * float64(cells)))
		row := paint("32", strings.Repeat("■", on)) + paint("90", strings.Repeat("□", max(cells-on, 0)))
		info := paint("90", fmt.Sprintf("  %3.0f%% busy", d.utilization*100))
		if cells < num_workers {
			info += paint("90", fmt.Sprintf(" (%d workers)", num_workers))
		}
		panels = append(panels, panel{priority: 40, lines: []string{label("Workers") + row + info}})
	}

	// --- modalities
	if len(s.modFiles) > 0 {
		mods := make([]string, 0, len(s.modFiles))
		for m := range s.modFiles {
			mods = append(mods, m)
		}
		sort.Slice(mods, func(i, j int) bool {
			if s.modFiles[mods[i]] == s.modFiles[mods[j]] {
				return mods[i] < mods[j]
			}
			return s.modFiles[mods[i]] > s.modFiles[mods[j]]
		})
		const maxMods = 8
		hidden := 0
		if len(mods) > maxMods {
			hidden = len(mods) - (maxMods - 1)
			mods = mods[:maxMods-1]
		}
		showBytes := false
		for _, v := range s.modBytes {
			showBytes = showBytes || v > 0
		}
		names := make([]string, len(mods))
		seriesCol := make([]string, len(mods))
		filesCol := make([]string, len(mods))
		bytesCol := make([]string, len(mods))
		pixelCol := make([]string, len(mods))
		sliceCol := make([]string, len(mods))
		nameW, seriesW, filesW, bytesW, pixelW, sliceW := 0, 0, 0, 0, 0, 0
		maxFiles := 0
		for i, m := range mods {
			name := m
			if v, ok := dicomModalityCodes[m]; ok {
				name = fmt.Sprintf("%s (%s)", v, m)
			} else if m == "" {
				name = "(no modality)"
			}
			names[i] = name
			seriesCol[i] = fmt_local.Sprintf("%d series", s.modSeries[m])
			filesCol[i] = fmt_local.Sprintf("%d files", s.modFiles[m])
			if showBytes {
				bytesCol[i] = FormatFileSize(float64(s.modBytes[m]), 1024.0)
			}
			nameW = max(nameW, utf8.RuneCountInString(name))
			seriesW = max(seriesW, len(seriesCol[i]))
			filesW = max(filesW, len(filesCol[i]))
			bytesW = max(bytesW, len(bytesCol[i]))
			pixelCol[i] = s.modPixel[m].format("px")
			pixelW = max(pixelW, utf8.RuneCountInString(pixelCol[i]))
			sliceCol[i] = s.modSlice[m].format("thick")
			sliceW = max(sliceW, utf8.RuneCountInString(sliceCol[i]))
			maxFiles = max(maxFiles, s.modFiles[m])
		}
		numbersW := seriesW + filesW + 4
		if showBytes {
			numbersW += bytesW + 3
		}
		if pixelW > 0 {
			numbersW += pixelW + 3
		}
		if sliceW > 0 {
			numbersW += sliceW + 3
		}
		nameW = min(nameW, 40, max(width-numbersW-3-6, 8))
		barW := min(max(width-nameW-numbersW-3, 3), 50)
		lines := []string{"", " " + paint("1", "Modality") + paint("90", " files")}
		for i, m := range mods {
			c := modalityColor(m, i)
			nums := padLeft(filesCol[i], filesW) + paint("90", " · ") + padLeft(seriesCol[i], seriesW)
			if showBytes {
				nums += paint("90", " · ") + padLeft(bytesCol[i], bytesW)
			}
			// pixel size and slice thickness, padded so that the columns line up
			if pixelW > 0 && (pixelCol[i] != "" || sliceCol[i] != "") {
				sep := paint("90", " · ")
				if pixelCol[i] == "" {
					sep = "   "
				}
				nums += sep + padRight(pixelCol[i], pixelW)
			}
			if sliceCol[i] != "" {
				nums += paint("90", " · ") + sliceCol[i]
			}
			name := truncateVisible(names[i], nameW)
			lines = append(lines, " "+paint(c, padRight(name, nameW))+" "+
				paint(c, hbar(float64(s.modFiles[m]), float64(maxFiles), barW))+" "+nums)
		}
		if hidden > 0 {
			lines = append(lines, paint("90", fmt.Sprintf(" … %d more modalities", hidden)))
		}
		panels = append(panels, panel{priority: 90, lines: lines})
	}

	// --- devices (Manufacturer and ManufacturerModelName)
	if len(s.devFiles) > 0 {
		panels = append(panels, deviceTagPanels(s, width)...)
	}

	// --- study dates
	if len(s.studies) > 0 {
		title := label("Study dates") + fmt_local.Sprintf("%d studies", len(s.studies))
		dates := func(w int) []string { return datePanel(title, &s.studyDates, "34", w) }
		panels = append(panels, panel{priority: 10, lines: append([]string{""}, sideBySide(width, dates, func(w int) []string { return timePanel(s, w) })...)})
	}

	// --- demographics: age, sex and pregnancy status
	if len(s.patients) > 0 {
		panels = append(panels, panel{priority: 12, lines: ageWeightPanel(s, width)})

		var lines []string
		sexes := []struct{ key, name, color string }{
			{"M", "male", "34"}, {"F", "female", "35"}, {"O", "other", "33"}, {"", "unknown", "90"},
		}
		var vals []int
		var colors, legend []string
		for _, x := range sexes {
			if n := s.sex[x.key]; n > 0 {
				vals = append(vals, n)
				colors = append(colors, x.color)
				legend = append(legend, legendMark(len(legend), x.color)+" "+x.name+" "+fmt_local.Sprintf("%d", n))
			}
		}
		lines = append(lines, label("Sex")+stackedBar(vals, colors, 16)+"  "+strings.Join(legend, "  "))

		states := []struct{ key, name, color string }{
			{"1", "not pregnant", "32"}, {"2", "possibly pregnant", "33"}, {"3", "pregnant", "31;1"},
			{"4", "unknown", "90"}, {"", "not recorded", "90"},
		}
		vals, colors, legend = nil, nil, nil
		for _, x := range states {
			if n := s.pregnancy[x.key]; n > 0 {
				vals = append(vals, n)
				colors = append(colors, x.color)
				legend = append(legend, legendMark(len(legend), x.color)+" "+x.name+" "+fmt_local.Sprintf("%d", n))
			}
		}
		lines = append(lines, label("Pregnancy")+stackedBar(vals, colors, 16)+"  "+strings.Join(legend, "  ")+paint("90", " (studies)"))
		panels = append(panels, panel{priority: 25, lines: lines})
	}

	// --- images per series
	if len(s.seriesFiles) > 0 {
		maxB := 0
		for _, v := range s.sizeBuckets {
			maxB = max(maxB, v)
		}
		var items []string
		for i, v := range s.sizeBuckets {
			lbl := seriesSizeLabels[i]
			if i <= 1 && v > 0 {
				lbl = paint("33", lbl) // single images or very short series, localizer or incomplete?
			} else {
				lbl = paint("90", lbl)
			}
			items = append(items, lbl+" "+paint("35", vblock(float64(v), float64(maxB)))+" "+fmt_local.Sprintf("%d", v))
		}
		panels = append(panels, panel{priority: 30, lines: []string{"", label("Images/series") + strings.Join(items, "  ")}})
	}

	// --- skipped files
	if skipped > 0 {
		reasons := []struct {
			name  string
			n     int32
			color string
		}{
			{"extension", atomic.LoadInt32(&skipExtension), "90"},
			{"not DICOM", atomic.LoadInt32(&skipUnreadable), "31"},
			{"DICOMDIR", atomic.LoadInt32(&skipDICOMDIR), "34"},
			{"filter", atomic.LoadInt32(&skipFilter), "33"},
			{"symlink outside input", atomic.LoadInt32(&skipOutside), "35"},
			{"broken symlink", atomic.LoadInt32(&skipBrokenLink), "36"},
		}
		var vals []int
		var colors, legend []string
		for _, r := range reasons {
			if r.n == 0 {
				continue
			}
			vals = append(vals, int(r.n))
			colors = append(colors, r.color)
			legend = append(legend, legendMark(len(legend), r.color)+" "+r.name+" "+fmt_local.Sprintf("%d", r.n))
		}
		if len(vals) > 0 {
			line := label("Skipped") + stackedBar(vals, colors, 16) + "  " + strings.Join(legend, "  ")
			panels = append(panels, panel{priority: 80, lines: []string{line}})
		}
	}

	// --- warnings: renamed duplicates and empty tags
	var notes []string
	if n := atomic.LoadInt32(&renamedDuplicates); n > 0 {
		notes = append(notes, fmt_local.Sprintf("%d duplicate file names renamed (_001)", n))
	}
	if n := atomic.LoadInt32(&emptyTagFiles); n > 0 {
		notes = append(notes, fmt_local.Sprintf("%d files with empty tags in path (%s)", n, emptyFolderName))
	}
	if len(notes) > 0 {
		panels = append(panels, panel{priority: 85, lines: []string{label("Attention") + paint("33", "⚠ "+strings.Join(notes, " · "))}})
	}
	return panels
}

// manufacturerShortNames maps upper case manufacturer names to the name shown in the display.
var manufacturerShortNames = map[string]string{
	"GE MEDICAL SYSTEMS":      "GE",
	"PHILIPS MEDICAL SYSTEMS": "Philips",
}

// shortManufacturer returns a short display name for a manufacturer, ignoring case.
func shortManufacturer(m string) string {
	m = strings.TrimSpace(m)
	if short, ok := manufacturerShortNames[strings.ToUpper(m)]; ok {
		return short
	}
	return m
}

// devicePanel lists the number of series and files per manufacturer and model,
// in the same layout as the modalities.
func devicePanel(s *scanStats, width int) panel {
	keys := make([]string, 0, len(s.devFiles))
	for k := range s.devFiles {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if s.devFiles[keys[i]] == s.devFiles[keys[j]] {
			return s.devName[keys[i]] < s.devName[keys[j]]
		}
		return s.devFiles[keys[i]] > s.devFiles[keys[j]]
	})
	// minDevices are always shown, more rows are added if the terminal is high enough
	const minDevices = 5
	seriesCol := make([]string, len(keys))
	filesCol := make([]string, len(keys))
	nameW, seriesW, filesW, maxFiles := 0, 0, 0, 0
	for i, k := range keys {
		seriesCol[i] = fmt_local.Sprintf("%d series", s.devSeries[k])
		filesCol[i] = fmt_local.Sprintf("%d files", s.devFiles[k])
		nameW = max(nameW, utf8.RuneCountInString(s.devName[k]))
		seriesW = max(seriesW, len(seriesCol[i]))
		filesW = max(filesW, len(filesCol[i]))
		maxFiles = max(maxFiles, s.devFiles[k])
	}
	numbersW := seriesW + filesW + 3
	nameW = min(nameW, 40, max(width-numbersW-3-6, 8))
	barW := min(max(width-nameW-numbersW-3, 3), 30)
	p := panel{priority: 50, lines: []string{"", " " + paint("1", "Manufacturer") + paint("90", " model, files")}}
	// one color per manufacturer, the part of the key before "|" is the upper
	// case displayed manufacturer name, colors are given in the order of the list
	colors := map[string]string{}
	for i, k := range keys {
		maker := strings.SplitN(k, "|", 2)[0]
		c, ok := colors[maker]
		if !ok {
			c = fallbackColors[len(colors)%len(fallbackColors)]
			colors[maker] = c
		}
		name := truncateVisible(s.devName[k], nameW)
		nums := padLeft(filesCol[i], filesW) + paint("90", " · ") + padLeft(seriesCol[i], seriesW)
		row := " " + paint(c, padRight(name, nameW)) + " " +
			paint(c, hbar(float64(s.devFiles[k]), float64(maxFiles), barW)) + " " + nums
		if i < minDevices {
			p.lines = append(p.lines, row)
		} else {
			p.extra = append(p.extra, row)
		}
	}
	p.more = func(hidden int) string {
		return paint("90", fmt_local.Sprintf(" … %d more devices", hidden))
	}
	return p
}

// trialTagNames are short display names for the elements of group 0x0012.
var trialTagNames = map[uint16]string{
	0x0010: "Sponsor",
	0x0020: "Protocol ID",
	0x0021: "Protocol name",
	0x0022: "Protocol issuer",
	0x0023: "Other protocols",
	0x0030: "Site ID",
	0x0031: "Site name",
	0x0032: "Site issuer",
	0x0040: "Subject ID",
	0x0041: "Subject issuer",
	0x0042: "Reading ID",
	0x0043: "Reading issuer",
	0x0050: "Time point ID",
	0x0051: "Time point",
	0x0052: "Temporal offset",
	0x0053: "Temporal event",
	0x0054: "Time point type",
	0x0055: "Time point issuer",
	0x0060: "Coord. center",
	0x0062: "Identity removed",
	0x0063: "De-ident method",
	0x0064: "De-ident codes",
	0x0071: "Series ID",
	0x0072: "Series descr.",
	0x0073: "Series issuer",
	0x0081: "Ethics committee",
	0x0082: "Ethics approval",
	0x0083: "Consent",
	0x0084: "Distribution",
	0x0085: "Consent flag",
}

// trialTagsFirst are listed before all other 0x0012 elements, in this order:
// sponsor name, protocol ID, protocol name and site name.
var trialTagsFirst = []uint16{0x0010, 0x0020, 0x0021, 0x0031}

// trialTagsFirstRank returns the position of element in trialTagsFirst, or
// len(trialTagsFirst) for all other elements.
func trialTagsFirstRank(element uint16) int {
	for i, e := range trialTagsFirst {
		if e == element {
			return i
		}
	}
	return len(trialTagsFirst)
}

// trialTagName returns a short name for the element of group 0x0012.
func trialTagName(element uint16) string {
	if n, ok := trialTagNames[element]; ok {
		return n
	}
	if info, err := tag.Find(tag.Tag{Group: 0x0012, Element: element}); err == nil && info.Keyword != "" {
		return strings.Replace(info.Keyword, "ClinicalTrial", "", 1)
	}
	return fmt.Sprintf("(0012,%04X)", element)
}

const (
	bodyPartRows = 4 // minimum rows of the body part chart, including the "… more" row
	trialTagRows = 7 // minimum rows of the clinical trial chart, including the "… more" row
	tagBarWidth  = 10
)

// tagChartRow is one row of the body part and clinical trial charts.
type tagChartRow struct {
	name  string
	count int
	note  string // gray text after the count
	color string
}

// tagColumnData is a copy of the numbers for the body part and clinical trial
// charts. The live display draws the charts after the stats lock is released,
// so the charts must not read the maps of scanStats directly.
type tagColumnData struct {
	nSeries       int
	body          []tagChartRow
	trial         []tagChartRow
	trialElements []uint16 // elements of the trial rows
}

// newTagColumnData copies the rows of both charts from s, the caller must hold s.mu.
func newTagColumnData(s *scanStats) tagColumnData {
	nSeries := len(s.seriesModality)

	var body []tagChartRow
	for k, n := range s.bodyPart {
		r := tagChartRow{name: k, count: n, color: "36"}
		if k == "" {
			r.name, r.color = "(not recorded)", "90"
		}
		body = append(body, r)
	}
	sort.Slice(body, func(i, j int) bool {
		if body[i].count == body[j].count {
			return body[i].name < body[j].name
		}
		return body[i].count > body[j].count
	})

	elements := make([]uint16, 0, len(s.trialSeries))
	for e := range s.trialSeries {
		elements = append(elements, e)
	}
	// the trialTagsFirst in their order, then the most common first, equal counts in the order of the standard
	sort.Slice(elements, func(i, j int) bool {
		fi, fj := trialTagsFirstRank(elements[i]), trialTagsFirstRank(elements[j])
		if fi != fj {
			return fi < fj
		}
		a, b := s.trialSeries[elements[i]], s.trialSeries[elements[j]]
		if a == b {
			return elements[i] < elements[j]
		}
		return a > b
	})
	var trial []tagChartRow
	for _, e := range elements {
		r := tagChartRow{name: trialTagName(e), count: s.trialSeries[e], color: "34"}
		switch n := len(s.trialValues[e]); {
		case s.trialSequence[e]:
			r.note = "sequence"
		case n == 0:
			r.note = "empty"
		case n == 1:
			for v := range s.trialValues[e] {
				r.note = v
			}
		case n >= maxTrialValues:
			r.note = fmt_local.Sprintf("%d+ values", maxTrialValues)
		default:
			r.note = fmt_local.Sprintf("%d values", n)
		}
		trial = append(trial, r)
	}
	return tagColumnData{nSeries: nSeries, body: body, trial: trial, trialElements: elements}
}

// tagColumn draws the body part chart above the clinical trial chart, it is
// placed next to the devices. Bars are relative to the number of series.
// The column uses up to height lines (at least bodyPartRows and trialTagRows
// rows per chart), lines that are not needed for the data are not returned.
func (d tagColumnData) tagColumn(width int, height int) []string {
	nSeries, body, trial := d.nSeries, d.body, d.trial

	// shared columns so that the bars of both charts line up
	nameW, countW := 0, 0
	for _, r := range append(append([]tagChartRow{}, body...), trial...) {
		nameW = max(nameW, utf8.RuneCountInString(r.name))
		countW = max(countW, len(fmt_local.Sprintf("%d", r.count)))
	}
	nameW = min(nameW, 18)

	chart := func(rows []tagChartRow, maxRows int, what string) []string {
		var lines []string
		for i, r := range rows {
			if i == maxRows-1 && len(rows) > maxRows {
				lines = append(lines, paint("90", fmt_local.Sprintf(" … %d more %s", len(rows)-i, what)))
				break
			}
			line := " " + paint(r.color, padRight(truncateVisible(r.name, nameW), nameW)) + " " +
				paint(r.color, hbar(float64(r.count), float64(nSeries), tagBarWidth)) + " " +
				padLeft(fmt_local.Sprintf("%d", r.count), countW)
			if r.note != "" {
				line += " " + paint("90", r.note)
			}
			lines = append(lines, truncateVisible(line, width))
		}
		return lines
	}

	// rows per chart: the minimum, then the lines left are given in turns to the
	// charts that have hidden rows, starting with the clinical trial chart
	bodyRows, trialRows := min(len(body), bodyPartRows), min(len(trial), trialTagRows)
	trialTurn := true
	for left := height - 2 - bodyRows - trialRows; left > 0; left-- {
		hiddenBody, hiddenTrial := len(body)-bodyRows, len(trial)-trialRows
		if hiddenBody <= 0 && hiddenTrial <= 0 {
			break
		}
		if hiddenTrial > 0 && (trialTurn || hiddenBody <= 0) {
			trialRows++
		} else {
			bodyRows++
		}
		trialTurn = !trialTurn
	}

	lines := []string{" " + paint("1", "Body part") + paint("90", " series")}
	lines = append(lines, chart(body, bodyRows, "body parts")...)
	if len(trial) == 0 {
		return append(lines, " "+paint("1", "Clinical trial (0012)")+paint("90", " none"))
	}
	lines = append(lines, " "+paint("1", "Clinical trial (0012)")+paint("90", " series with tag"))
	return append(lines, chart(trial, trialRows, "tags")...)
}

// deviceTagPanels shows the devices and, next to them, the body part and clinical
// trial charts. The charts grow to the height of the device list that is shown.
// If the terminal is too narrow the charts are shown below the devices.
func deviceTagPanels(s *scanStats, width int) []panel {
	const minTagWidth, minDeviceWidth = 44, 60
	if width < minTagWidth+minDeviceWidth+3 {
		dev := devicePanel(s, width)
		tags := panel{priority: 45, lines: append([]string{""}, newTagColumnData(s).tagColumn(width, 0)...)}
		return []panel{dev, tags}
	}
	// the devices get what is left after a tag column of up to 60 cells
	dev := devicePanel(s, width-min(max(width*2/5, minTagWidth), 60)-3)
	leftW := 0
	for _, l := range append(append([]string{}, dev.lines...), dev.extra...) {
		leftW = max(leftW, visibleLen(l))
	}
	if dev.more != nil {
		leftW = max(leftW, visibleLen(dev.more(len(dev.extra))))
	}
	sep := "  " + paint("90", "│")
	rightW := width - leftW - 3

	// merge places the tag column next to the device lines, the first line of
	// the device panel is empty, the column starts there with an empty line so
	// that the titles of the devices and of the body part chart line up
	merge := func(left []string, right []string) []string {
		rows := append([]string{}, left...)
		for len(rows) < len(right) {
			rows = append(rows, "")
		}
		for i, r := range right {
			rows[i] = padRight(rows[i], leftW) + sep + r
		}
		return rows
	}
	// smallest version: the device rows without extra rows and the minimum tag column
	// build runs after the stats lock is released, it only uses this copy
	data := newTagColumnData(s)
	column := func(height int) []string {
		return append([]string{""}, data.tagColumn(rightW, height-1)...)
	}
	minRight := column(0)
	minH := max(dev.minLines(), len(minRight))
	devMin, _ := dev.expand(minH - dev.minLines())
	p := panel{priority: dev.priority, lines: merge(devMin, minRight)}
	p.build = func(spare int) ([]string, int) {
		// devices use the spare lines first, the tag column follows their height
		left, _ := dev.expand(minH - dev.minLines() + spare)
		right := column(max(len(left), len(minRight)))
		rows := merge(left, right)
		return rows, max(len(rows)-len(p.lines), 0)
	}
	return []panel{p}
}

// ageWeightPanel places the age and the weight charts next to each other,
// on narrow terminals the weight chart is shown below the age chart.
func ageWeightPanel(s *scanStats, width int) []string {
	return sideBySide(width, func(w int) []string { return agePanel(s, w) }, func(w int) []string { return weightPanel(s, w) })
}

// sideBySide draws two charts next to each other, each in half of the width.
// On narrow terminals the right chart is shown below the left chart.
func sideBySide(width int, leftFn, rightFn func(width int) []string) []string {
	sep := " " + paint("90", "│") + " "
	leftW := (width - 3) / 2
	rightW := width - 3 - leftW
	if leftW < 60 {
		return append(leftFn(width), rightFn(width)...)
	}
	left, right := leftFn(leftW), rightFn(rightW)
	rows := max(len(left), len(right))
	lines := make([]string, rows)
	for i := 0; i < rows; i++ {
		l, r := "", ""
		if i < len(left) {
			l = truncateVisible(left[i], leftW)
		}
		if i < len(right) {
			r = truncateVisible(right[i], rightW)
		}
		lines[i] = padRight(l, leftW) + sep + r
	}
	return lines
}

// timePanel draws the number of studies per hour of the day of StudyTime.
func timePanel(s *scanStats, width int) []string {
	n := 0
	for _, c := range s.studyHours {
		n += c
	}
	header := label("Study time") + fmt_local.Sprintf("%d studies", n)
	if n > 0 {
		header += paint("90", " · by hour of day")
	}
	if s.timeMissing > 0 {
		header += paint("31", fmt_local.Sprintf(" · %d without time", s.timeMissing))
	}
	if s.timeOdd > 0 {
		header += paint("31", fmt_local.Sprintf(" · %d implausible", s.timeOdd))
	}
	if n == 0 {
		return []string{header}
	}
	labels := make([]string, 24)
	for h := 0; h < 24; h += 6 {
		labels[h] = strconv.Itoa(h)
	}
	return append([]string{header}, columnChart(s.studyHours, labels, "34", width)...)
}

// weightPanel draws the number of studies per patient weight in kg.
func weightPanel(s *scanStats, width int) []string {
	n, median, lightest, heaviest := histStats(s.weights)
	header := label("Weight") + fmt_local.Sprintf("%d studies", n)
	if n > 0 {
		header += paint("90", fmt.Sprintf(" · median %d (%d–%d) kg", median, lightest, heaviest))
	}
	if s.weightMissing > 0 {
		header += paint("31", fmt_local.Sprintf(" · %d without weight", s.weightMissing))
	}
	if s.weightOdd > 0 {
		header += paint("31", fmt_local.Sprintf(" · %d implausible", s.weightOdd))
	}
	if n == 0 {
		return []string{header}
	}
	// the axis starts at 0 and ends at the next multiple of 10 above the heaviest patient
	last := (heaviest/10 + 1) * 10
	counts := make([]int, last+1)
	labels := make([]string, last+1)
	for w := 0; w <= last; w++ {
		counts[w] = s.weights[w]
		if w%20 == 0 {
			labels[w] = strconv.Itoa(w)
		}
	}
	return append([]string{header}, columnChart(counts, labels, "36", width)...)
}

// agePanel draws the number of studies per patient age in years.
func agePanel(s *scanStats, width int) []string {
	n, median, youngest, oldest := ageStats(s)
	header := label("Age") + fmt_local.Sprintf("%d studies", n)
	if n > 0 {
		header += paint("90", fmt.Sprintf(" · median %d (%d–%d) years", median, youngest, oldest))
	}
	if s.ageMissing > 0 {
		header += paint("31", fmt_local.Sprintf(" · %d without age", s.ageMissing))
	}
	if s.ageOdd > 0 {
		header += paint("31", fmt_local.Sprintf(" · %d implausible (over %d)", s.ageOdd, maxAge))
	}
	if n == 0 {
		return []string{header}
	}
	// the axis starts at 0 and ends at the next multiple of 10 above the oldest patient
	last := (oldest/10 + 1) * 10
	counts := make([]int, last+1)
	labels := make([]string, last+1)
	for age := 0; age <= last; age++ {
		counts[age] = s.ages[age]
		if age%10 == 0 {
			labels[age] = strconv.Itoa(age)
		}
	}
	return append([]string{header}, columnChart(counts, labels, "32", width)...)
}

var monthNames = []string{"?", "Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"}

// datePanel draws a column chart of the dates in h per year (or per month if
// all dates are from the same year) below the title line. Missing and
// implausible dates are listed in the title.
func datePanel(title string, h *dateHist, color string, width int) []string {
	header := title
	if h.missing > 0 {
		header += paint("31", fmt_local.Sprintf(" · %d without date", h.missing))
	}
	if h.odd > 0 {
		header += paint("31", fmt_local.Sprintf(" · %d implausible (before %s or in the future)", h.odd, strconv.Itoa(h.minYear))) // a year has no thousands separator
	}
	if len(h.buckets) == 0 {
		return []string{header}
	}
	minYear, maxYear := math.MaxInt, 0
	for k := range h.buckets {
		minYear = min(minYear, k/100)
		maxYear = max(maxYear, k/100)
	}
	// bucket keys and labels
	var counts []int
	var labels []string
	if minYear == maxYear {
		counts = make([]int, 13)
		for k, v := range h.buckets {
			counts[k%100] += v
		}
		if counts[0] == 0 { // all dates have a month
			counts = counts[1:]
			labels = monthNames[1:]
		} else {
			labels = monthNames
		}
		header += paint("90", fmt.Sprintf(" · %d by month", minYear))
	} else {
		for y := minYear; y <= maxYear; y++ {
			labels = append(labels, strconv.Itoa(y))
		}
		counts = make([]int, len(labels))
		for k, v := range h.buckets {
			counts[k/100-minYear] += v
		}
	}
	return append([]string{header}, columnChart(counts, labels, color, width)...)
}

// columnChart draws counts as a 3 row high column chart with an axis line
// below that shows the labels where there is space (empty labels are skipped).
func columnChart(counts []int, labels []string, color string, width int) []string {
	avail := max(width-labelWidth-1, 10)
	// combine buckets if there are more than fit into the line
	group := (len(counts) + avail - 1) / avail
	if group > 1 {
		var c2 []int
		var l2 []string
		for i := 0; i < len(counts); i += group {
			sum := 0
			for j := i; j < min(i+group, len(counts)); j++ {
				sum += counts[j]
			}
			c2 = append(c2, sum)
			l := ""
			for j := i; j < min(i+group, len(labels)) && l == ""; j++ {
				l = labels[j] // keep a label of the combined buckets
			}
			l2 = append(l2, l)
		}
		counts, labels = c2, l2
	}
	colW := min(max(avail/len(counts), 1), 4)
	maxC := 0
	for _, c := range counts {
		maxC = max(maxC, c)
	}
	const rows = 3
	var lines []string
	for r := rows - 1; r >= 0; r-- {
		var b strings.Builder
		for _, c := range counts {
			units := int(math.Round(float64(c) / float64(maxC) * rows * 8))
			if c > 0 && units == 0 {
				units = 1
			}
			cell := units - r*8
			var ch string
			switch {
			case cell >= 8:
				ch = "█"
			case cell > 0:
				ch = vLevels[cell]
			case r == 0 && c == 0:
				ch = paint("90", "·")
				if !noColor && color != "" {
					ch += "\033[" + color + "m" // paint ends with a reset, continue in the chart color
				}
			default:
				ch = " "
			}
			glyph := ch
			if colW > 1 {
				glyph = strings.Repeat(ch, colW-1) + " "
			}
			b.WriteString(glyph)
		}
		lines = append(lines, padRight("", labelWidth)+paint(color, b.String()))
	}
	// axis labels, place a label where there is space
	axis := []rune(strings.Repeat(" ", len(counts)*colW+4))
	next := 0
	for i, l := range labels {
		pos := i * colW
		if pos < next || pos+len(l) > len(axis) {
			continue
		}
		copy(axis[pos:], []rune(l))
		next = pos + len(l) + 1
	}
	lines = append(lines, padRight("", labelWidth)+paint("90", strings.TrimRight(string(axis), " ")))
	return lines
}

// startLiveDisplay redraws the display every 250ms until stop is closed, it
// draws a final frame before closing finished.
func startLiveDisplay(stop <-chan struct{}, finished chan<- struct{}) {
	d := &liveDisplay{}
	ticker := time.NewTicker(250 * time.Millisecond)
	go func() {
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				spinner_c++
				d.sample()
				d.draw(false)
			case <-stop:
				d.sample()
				d.draw(true)
				close(finished)
				return
			}
		}
	}()
}
