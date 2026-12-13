// Code written 2024 by Hauke Bartsch.
// Use of this source code is governed by the GNU General Public License
// version 3 (GPLv3) that can be found in the LICENSE file.

// Output for programs and language models: a structured summary that is
// written once at the end (-summary json|text) and, if stdout is not a
// terminal, two plain progress lines at regular intervals while sdcm runs.

package main

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/suyashkumar/dicom/pkg/tag"
)

// defaultProgressInterval is the time between two progress reports if stdout
// is not a terminal, SDCM_PROGRESS_SECONDS overrides it.
const defaultProgressInterval = 10 * time.Second

// progressPrefix starts every progress line, so that the lines are easy to find in a log.
const progressPrefix = "[sdcm] "

// parseSummaryFlag splits the value of -summary into a format (json or text)
// and an optional file name ("json:report.json"). An empty value returns "", "".
func parseSummaryFlag(v string) (format string, file string, err error) {
	if v == "" {
		return "", "", nil
	}
	format, file, _ = strings.Cut(v, ":")
	format = strings.ToLower(strings.TrimSpace(format))
	if format != "json" && format != "text" {
		return "", "", fmt.Errorf("unknown -summary \"%s\", use json, text, json:<file> or text:<file>", v)
	}
	return format, file, nil
}

// progressInterval returns the time between two progress reports.
func progressInterval() time.Duration {
	if v := os.Getenv("SDCM_PROGRESS_SECONDS"); v != "" {
		if s, err := strconv.ParseFloat(v, 64); err == nil && s > 0 {
			return time.Duration(s * float64(time.Second))
		}
	}
	return defaultProgressInterval
}

// ---------------------------------------------------------------------------
// the summary data, shared by the json and the text output
// ---------------------------------------------------------------------------

type summaryRange struct {
	Median float64 `json:"median"`
	Min    float64 `json:"min"`
	Max    float64 `json:"max"`
}

type summaryModality struct {
	Code             string        `json:"code"` // empty if the files have no Modality tag
	Name             string        `json:"name"`
	Files            int           `json:"files"`
	Series           int           `json:"series"`
	InputBytes       int64         `json:"input_bytes"`
	PixelSpacingMM   *summaryRange `json:"pixel_spacing_mm,omitempty"`
	SliceThicknessMM *summaryRange `json:"slice_thickness_mm,omitempty"`
}

type summaryDevice struct {
	Manufacturer string `json:"manufacturer"`
	Model        string `json:"model"`
	Files        int    `json:"files"`
	Series       int    `json:"series"`
}

type summaryBodyPart struct {
	BodyPart *string `json:"body_part"` // null if BodyPartExamined is not recorded
	Series   int     `json:"series"`
}

type summaryTrialTag struct {
	Tag             string   `json:"tag"`
	Keyword         string   `json:"keyword,omitempty"`
	Name            string   `json:"name"`
	Series          int      `json:"series"`
	Sequence        bool     `json:"sequence"`
	Values          []string `json:"values"`
	ValuesTruncated bool     `json:"values_truncated"` // more than maxTrialValues distinct values exist
}

type summaryDates struct {
	ByYear      map[string]int `json:"by_year"`
	FirstYear   int            `json:"first_year,omitempty"`
	LastYear    int            `json:"last_year,omitempty"`
	Missing     int            `json:"missing"`
	Implausible int            `json:"implausible"`
}

type summaryAge struct {
	Studies     int            `json:"studies"` // studies with a plausible age
	Median      *int           `json:"median_years"`
	Min         *int           `json:"min_years"`
	Max         *int           `json:"max_years"`
	ByYears     map[string]int `json:"by_years"`
	Missing     int            `json:"missing"`
	Implausible int            `json:"implausible"`
}

type summaryTimes struct {
	ByHour      []int `json:"by_hour"` // studies per hour of the day, index 0-23
	Missing     int   `json:"missing"`
	Implausible int   `json:"implausible"`
}

type summaryWeight struct {
	Studies     int            `json:"studies"` // studies with a plausible weight
	Median      *int           `json:"median_kg"`
	Min         *int           `json:"min_kg"`
	Max         *int           `json:"max_kg"`
	ByKg        map[string]int `json:"by_kg"`
	Missing     int            `json:"missing"`
	Implausible int            `json:"implausible"`
}

type summarySkipped struct {
	Total          int `json:"total"`
	Extension      int `json:"extension"`
	NotDICOM       int `json:"not_dicom"`
	DICOMDIR       int `json:"dicomdir"`
	Filter         int `json:"filter"`
	SymlinkOutside int `json:"symlink_outside_input"`
	BrokenSymlink  int `json:"broken_symlink"`
}

type summaryCount struct {
	Name  string `json:"name"`
	Count int    `json:"count"`
}

type summary struct {
	Tool              string            `json:"tool"`
	Version           string            `json:"version"`
	Status            string            `json:"status"`
	ElapsedSeconds    float64           `json:"elapsed_seconds"`
	Input             []string          `json:"input"`
	Output            string            `json:"output"`
	Method            string            `json:"method"`
	FolderFormat      string            `json:"folder_format"`
	FilesSorted       int               `json:"files_sorted"`
	InputBytes        int64             `json:"input_bytes"`
	BytesWritten      int64             `json:"bytes_written"`
	Skipped           summarySkipped    `json:"skipped"`
	RenamedDuplicates int               `json:"renamed_duplicates"`
	EmptyTagPaths     int               `json:"files_with_empty_tags_in_path"`
	Workers           int               `json:"workers"`
	WorkerUtil        float64           `json:"worker_utilization"`
	Patients          int               `json:"patients"`
	Studies           int               `json:"studies"`
	Series            int               `json:"series"`
	Modalities        []summaryModality `json:"modalities"`
	Devices           []summaryDevice   `json:"devices"`
	BodyParts         []summaryBodyPart `json:"body_parts"`
	ClinicalTrialTags []summaryTrialTag `json:"clinical_trial_tags"`
	StudyDates        summaryDates      `json:"study_dates"`
	StudyTimes        summaryTimes      `json:"study_times"`
	Age               summaryAge        `json:"age_at_study"`
	Weight            summaryWeight     `json:"weight_at_study"`
	Sex               []summaryCount    `json:"sex_patients"`
	Pregnancy         []summaryCount    `json:"pregnancy_status_studies"`
	ImagesPerSeries   []summaryCount    `json:"images_per_series"`
}

func newRange(v *valueStat) *summaryRange {
	if v == nil || v.n == 0 {
		return nil
	}
	// values are rounded to the resolution of the histogram, DICOM stores many as float32
	round := func(x float64) float64 { return math.Round(x*valueStatResolution) / valueStatResolution }
	return &summaryRange{Median: v.median(), Min: round(v.min), Max: round(v.max)}
}

// ageStats returns the number of studies with a plausible age and the median,
// youngest and oldest age (-1 if there are none).
func ageStats(s *scanStats) (n, median, youngest, oldest int) {
	return histStats(s.ages)
}

// histStats returns the number of entries and the median, smallest and
// largest key of a histogram with non-negative keys (-1 if it is empty).
func histStats(h map[int]int) (n, median, lo, hi int) {
	median, lo, hi = -1, -1, -1
	for k, c := range h {
		n += c
		hi = max(hi, k)
	}
	half, seen := (n+1)/2, 0
	for k := 0; k <= hi; k++ {
		if h[k] == 0 {
			continue
		}
		if lo < 0 {
			lo = k
		}
		seen += h[k]
		if median < 0 && seen >= half {
			median = k
		}
	}
	return n, median, lo, hi
}

// newSummary copies all statistics, input and output are the paths given on the command line.
func newSummary(input []string, output string, status string) summary {
	s := stats
	s.mu.Lock()
	defer s.mu.Unlock()

	elapsed := time.Since(startTime).Seconds()
	busy := float64(atomic.LoadInt64(&workerBusyNanos)) / 1e9
	util := 0.0
	if elapsed > 0 {
		util = math.Min(busy/elapsed/float64(max(num_workers, 1)), 1)
	}
	sum := summary{
		Tool:           "sdcm",
		Version:        version + compileDate,
		Status:         status,
		ElapsedSeconds: math.Round(elapsed*1000) / 1000,
		Input:          input,
		Output:         output,
		Method:         methodFlag,
		FolderFormat:   outputFolderFlag,
		FilesSorted:    int(atomic.LoadInt32(&counter)),
		BytesWritten:   atomic.LoadInt64(&bytesWritten),
		Skipped: summarySkipped{
			Total:          int(atomic.LoadInt32(&counterError)),
			Extension:      int(atomic.LoadInt32(&skipExtension)),
			NotDICOM:       int(atomic.LoadInt32(&skipUnreadable)),
			DICOMDIR:       int(atomic.LoadInt32(&skipDICOMDIR)),
			Filter:         int(atomic.LoadInt32(&skipFilter)),
			SymlinkOutside: int(atomic.LoadInt32(&skipOutside)),
			BrokenSymlink:  int(atomic.LoadInt32(&skipBrokenLink)),
		},
		RenamedDuplicates: int(atomic.LoadInt32(&renamedDuplicates)),
		EmptyTagPaths:     int(atomic.LoadInt32(&emptyTagFiles)),
		Workers:           num_workers,
		WorkerUtil:        math.Round(util*100) / 100,
		Patients:          len(s.patients),
		Studies:           len(s.studies),
		Series:            len(s.seriesFiles),
		Modalities:        []summaryModality{},
		Devices:           []summaryDevice{},
		BodyParts:         []summaryBodyPart{},
		ClinicalTrialTags: []summaryTrialTag{},
	}

	// modalities, most files first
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
	for _, m := range mods {
		name := dicomModalityCodes[m]
		if m == "" {
			name = "(no modality)"
		}
		sum.InputBytes += s.modBytes[m]
		sum.Modalities = append(sum.Modalities, summaryModality{
			Code: m, Name: name, Files: s.modFiles[m], Series: s.modSeries[m], InputBytes: s.modBytes[m],
			PixelSpacingMM: newRange(s.modPixel[m]), SliceThicknessMM: newRange(s.modSlice[m]),
		})
	}

	// devices, most files first
	devs := make([]string, 0, len(s.devFiles))
	for k := range s.devFiles {
		devs = append(devs, k)
	}
	sort.Slice(devs, func(i, j int) bool {
		if s.devFiles[devs[i]] == s.devFiles[devs[j]] {
			return s.devName[devs[i]] < s.devName[devs[j]]
		}
		return s.devFiles[devs[i]] > s.devFiles[devs[j]]
	})
	for _, k := range devs {
		sum.Devices = append(sum.Devices, summaryDevice{
			Manufacturer: s.devMaker[k], Model: s.devModel[k], Files: s.devFiles[k], Series: s.devSeries[k],
		})
	}

	// body part and clinical trial tags, in the order of the display
	parts := make([]string, 0, len(s.bodyPart))
	for k := range s.bodyPart {
		parts = append(parts, k)
	}
	sort.Slice(parts, func(i, j int) bool {
		if s.bodyPart[parts[i]] == s.bodyPart[parts[j]] {
			return parts[i] < parts[j]
		}
		return s.bodyPart[parts[i]] > s.bodyPart[parts[j]]
	})
	for _, k := range parts {
		bp := summaryBodyPart{Series: s.bodyPart[k]}
		if k != "" {
			bp.BodyPart = &k
		}
		sum.BodyParts = append(sum.BodyParts, bp)
	}
	for _, e := range newTagColumnData(s).trialElements {
		t := tag.Tag{Group: 0x0012, Element: e}
		st := summaryTrialTag{
			Tag:      fmt.Sprintf("(0012,%04X)", e),
			Name:     trialTagName(e),
			Series:   s.trialSeries[e],
			Sequence: s.trialSequence[e],
			Values:   []string{},
		}
		if info, err := tag.Find(t); err == nil {
			st.Keyword = info.Keyword
		}
		for v := range s.trialValues[e] {
			st.Values = append(st.Values, v)
		}
		sort.Strings(st.Values)
		st.ValuesTruncated = len(st.Values) >= maxTrialValues
		sum.ClinicalTrialTags = append(sum.ClinicalTrialTags, st)
	}

	// study dates per year
	sum.StudyDates = summaryDates{ByYear: map[string]int{}, Missing: s.studyDates.missing, Implausible: s.studyDates.odd}
	for k, v := range s.studyDates.buckets {
		y := k / 100
		sum.StudyDates.ByYear[strconv.Itoa(y)] += v
		if sum.StudyDates.FirstYear == 0 || y < sum.StudyDates.FirstYear {
			sum.StudyDates.FirstYear = y
		}
		sum.StudyDates.LastYear = max(sum.StudyDates.LastYear, y)
	}

	// study times per hour of the day
	sum.StudyTimes = summaryTimes{ByHour: append([]int{}, s.studyHours...), Missing: s.timeMissing, Implausible: s.timeOdd}

	// age
	n, median, youngest, oldest := ageStats(s)
	sum.Age = summaryAge{Studies: n, ByYears: map[string]int{}, Missing: s.ageMissing, Implausible: s.ageOdd}
	if n > 0 {
		sum.Age.Median, sum.Age.Min, sum.Age.Max = &median, &youngest, &oldest
	}
	for age, c := range s.ages {
		sum.Age.ByYears[strconv.Itoa(age)] = c
	}

	// weight
	wn, wMedian, lightest, heaviest := histStats(s.weights)
	sum.Weight = summaryWeight{Studies: wn, ByKg: map[string]int{}, Missing: s.weightMissing, Implausible: s.weightOdd}
	if wn > 0 {
		sum.Weight.Median, sum.Weight.Min, sum.Weight.Max = &wMedian, &lightest, &heaviest
	}
	for w, c := range s.weights {
		sum.Weight.ByKg[strconv.Itoa(w)] = c
	}

	for _, x := range []struct{ key, name string }{{"M", "male"}, {"F", "female"}, {"O", "other"}, {"", "unknown"}} {
		if c := s.sex[x.key]; c > 0 {
			sum.Sex = append(sum.Sex, summaryCount{x.name, c})
		}
	}
	for _, x := range []struct{ key, name string }{
		{"1", "not pregnant"}, {"2", "possibly pregnant"}, {"3", "pregnant"}, {"4", "unknown"}, {"", "not recorded"},
	} {
		if c := s.pregnancy[x.key]; c > 0 {
			sum.Pregnancy = append(sum.Pregnancy, summaryCount{x.name, c})
		}
	}
	for i, c := range s.sizeBuckets {
		sum.ImagesPerSeries = append(sum.ImagesPerSeries, summaryCount{seriesSizeLabels[i], c})
	}
	return sum
}

// ---------------------------------------------------------------------------
// writers
// ---------------------------------------------------------------------------

func (sum summary) writeJSON(w io.Writer) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(sum)
}

// mmRange prints a range of values in mm, or a single value if all are the same.
func mmRange(r *summaryRange) string {
	if formatMM(r.Min) == formatMM(r.Max) {
		return formatMM(r.Min) + " mm"
	}
	return formatMM(r.Median) + " mm (range " + formatMM(r.Min) + "-" + formatMM(r.Max) + ")"
}

func counts(c []summaryCount) string {
	var parts []string
	for _, x := range c {
		parts = append(parts, fmt.Sprintf("%s %d", x.Name, x.Count))
	}
	if len(parts) == 0 {
		return "none"
	}
	return strings.Join(parts, ", ")
}

// maxTextValues is the number of values per clinical trial tag listed in the text summary.
const maxTextValues = 10

// writeText writes the summary as plain text without colors or bars, all rows are listed.
func (sum summary) writeText(w io.Writer) error {
	var b strings.Builder
	p := func(format string, a ...any) { fmt.Fprintf(&b, format, a...) }

	p("SDCM SUMMARY\n")
	p("status: %s in %.3fs\n", sum.Status, sum.ElapsedSeconds)
	p("input: %s\n", strings.Join(sum.Input, ", "))
	p("output: %s (method %s)\n", sum.Output, sum.Method)
	p("files sorted: %d (input %s", sum.FilesSorted, FormatFileSize(float64(sum.InputBytes), 1000.0))
	if sum.Method == "copy" {
		p(", written %s", FormatFileSize(float64(sum.BytesWritten), 1000.0))
	}
	p(")\n")
	sk := sum.Skipped
	p("skipped: %d", sk.Total)
	if sk.Total > 0 {
		var parts []string
		for _, x := range []summaryCount{
			{"extension", sk.Extension}, {"not DICOM", sk.NotDICOM}, {"DICOMDIR", sk.DICOMDIR},
			{"filter", sk.Filter}, {"symlink outside input", sk.SymlinkOutside}, {"broken symlink", sk.BrokenSymlink},
		} {
			if x.Count > 0 {
				parts = append(parts, fmt.Sprintf("%s %d", x.Name, x.Count))
			}
		}
		p(" (%s)", strings.Join(parts, ", "))
	}
	p("\n")
	if sum.RenamedDuplicates > 0 {
		p("attention: %d duplicate file names renamed (_001)\n", sum.RenamedDuplicates)
	}
	if sum.EmptyTagPaths > 0 {
		p("attention: %d files with empty tags in path (%s)\n", sum.EmptyTagPaths, emptyFolderName)
	}
	p("patients: %d, studies: %d, series: %d\n", sum.Patients, sum.Studies, sum.Series)

	p("\nmodalities (%d):\n", len(sum.Modalities))
	for _, m := range sum.Modalities {
		name := m.Code
		if m.Name != "" && m.Code != "" {
			name += " " + m.Name
		} else if m.Code == "" {
			name = m.Name
		}
		p("  %s: %d files, %d series, %s", name, m.Files, m.Series, FormatFileSize(float64(m.InputBytes), 1000.0))
		if m.PixelSpacingMM != nil {
			p(", pixel spacing %s", mmRange(m.PixelSpacingMM))
		}
		if m.SliceThicknessMM != nil {
			p(", slice thickness %s", mmRange(m.SliceThicknessMM))
		}
		p("\n")
	}

	p("\ndevices, manufacturer / model (%d):\n", len(sum.Devices))
	for _, d := range sum.Devices {
		maker, model := d.Manufacturer, d.Model
		if maker == "" {
			maker = "(no manufacturer)"
		}
		if model == "" {
			model = "(no model)"
		}
		p("  %s / %s: %d files, %d series\n", maker, model, d.Files, d.Series)
	}

	p("\nbody part examined (series):\n")
	for _, bp := range sum.BodyParts {
		name := "(not recorded)"
		if bp.BodyPart != nil {
			name = *bp.BodyPart
		}
		p("  %s: %d\n", name, bp.Series)
	}

	p("\nclinical trial and de-identification tags, group 0012 (series with tag):\n")
	if len(sum.ClinicalTrialTags) == 0 {
		p("  none\n")
	}
	for _, t := range sum.ClinicalTrialTags {
		p("  %s %s: %d series", t.Tag, t.Name, t.Series)
		switch {
		case t.Sequence:
			p(", sequence")
		case len(t.Values) == 0:
			p(", empty")
		default:
			shown := t.Values[:min(len(t.Values), maxTextValues)]
			if len(t.Values) == 1 {
				p(", value: %s", t.Values[0])
			} else {
				p(", %d values: %s", len(t.Values), strings.Join(shown, " | "))
			}
			if len(t.Values) > len(shown) || t.ValuesTruncated {
				p(" | ... (all values in -summary json)")
			}
		}
		p("\n")
	}

	p("\nstudy dates (studies by year):")
	years := make([]string, 0, len(sum.StudyDates.ByYear))
	for y := range sum.StudyDates.ByYear {
		years = append(years, y)
	}
	sort.Strings(years)
	for i, y := range years {
		sep := ","
		if i == 0 {
			sep = ""
		}
		p("%s %s %d", sep, y, sum.StudyDates.ByYear[y])
	}
	p("\n  missing %d, implausible %d\n", sum.StudyDates.Missing, sum.StudyDates.Implausible)
	p("study times (studies by hour):")
	first := true
	for h, c := range sum.StudyTimes.ByHour {
		if c > 0 {
			if !first {
				p(",")
			}
			p(" %02d %d", h, c)
			first = false
		}
	}
	p("\n  missing %d, implausible %d\n", sum.StudyTimes.Missing, sum.StudyTimes.Implausible)

	a := sum.Age
	p("\nage at study (studies): %d with age", a.Studies)
	if a.Median != nil {
		p(", median %d years, range %d-%d", *a.Median, *a.Min, *a.Max)
	}
	p(", missing %d, implausible %d\n", a.Missing, a.Implausible)
	if a.Studies > 0 { // per decade, the json has single years
		decades := map[int]int{}
		for k, c := range a.ByYears {
			age, _ := strconv.Atoi(k)
			decades[age/10] += c
		}
		var parts []string
		for d := 0; d <= *a.Max/10; d++ {
			if decades[d] > 0 {
				parts = append(parts, fmt.Sprintf("%d-%d %d", d*10, d*10+9, decades[d]))
			}
		}
		p("  by decade: %s\n", strings.Join(parts, ", "))
	}
	wt := sum.Weight
	p("weight at study (studies): %d with weight", wt.Studies)
	if wt.Median != nil {
		p(", median %d kg, range %d-%d", *wt.Median, *wt.Min, *wt.Max)
	}
	p(", missing %d, implausible %d\n", wt.Missing, wt.Implausible)
	p("sex (patients): %s\n", counts(sum.Sex))
	p("pregnancy status (studies): %s\n", counts(sum.Pregnancy))
	p("images per series (series): %s\n", counts(sum.ImagesPerSeries))
	p("workers: %d, %.0f%% busy on average\n", sum.Workers, sum.WorkerUtil*100)

	_, err := io.WriteString(w, b.String())
	return err
}

// writeSummary writes the summary in format to file, or to stdout if file is empty.
func writeSummary(sum summary, format string, file string) error {
	var w io.Writer = os.Stdout
	if file != "" {
		f, err := os.Create(file)
		if err != nil {
			return fmt.Errorf("cannot write summary: %w", err)
		}
		defer f.Close()
		w = f
	}
	if format == "json" {
		return sum.writeJSON(w)
	}
	return sum.writeText(w)
}

// ---------------------------------------------------------------------------
// progress lines, used instead of the live display if stdout is not a terminal
// ---------------------------------------------------------------------------

// progressLines returns two lines with the state of a running sort.
func progressLines() [2]string {
	s := stats
	s.mu.Lock()
	defer s.mu.Unlock()
	elapsed := time.Since(startTime)
	n := atomic.LoadInt32(&counter)
	rate := 0.0
	if elapsed > 0 {
		rate = float64(n) / elapsed.Seconds()
	}
	first := fmt.Sprintf("%sstill running after %s: %d files sorted (%.0f files/s), %d skipped",
		progressPrefix, elapsed.Round(time.Second), n, rate, atomic.LoadInt32(&counterError))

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
	var parts []string
	for i, m := range mods {
		if i == 5 {
			parts = append(parts, fmt.Sprintf("+%d more", len(mods)-i))
			break
		}
		name := m
		if name == "" {
			name = "(none)"
		}
		parts = append(parts, fmt.Sprintf("%s %d", name, s.modFiles[m]))
	}
	modText := "none yet"
	if len(parts) > 0 {
		modText = strings.Join(parts, ", ")
	}
	second := fmt.Sprintf("%sso far %d patients, %d studies, %d series; files by modality: %s; a summary follows when done",
		progressPrefix, len(s.patients), len(s.studies), len(s.seriesFiles), modText)
	return [2]string{first, second}
}

// startProgress writes progressLines to w every interval until stop is
// closed, then it writes a final line and closes finished.
func startProgress(w io.Writer, interval time.Duration, stop <-chan struct{}, finished chan<- struct{}) {
	ticker := time.NewTicker(interval)
	go func() {
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				l := progressLines()
				fmt.Fprintf(w, "%s\n%s\n", l[0], l[1])
			case <-stop:
				fmt.Fprintf(w, "%sfinished in %s: %d files sorted, %d skipped\n", progressPrefix,
					time.Since(startTime).Round(time.Millisecond), atomic.LoadInt32(&counter), atomic.LoadInt32(&counterError))
				close(finished)
				return
			}
		}
	}()
}
