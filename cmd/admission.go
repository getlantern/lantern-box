package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/sagernet/sing-box/log"

	"github.com/getlantern/lantern-box/internal/overload"
	"github.com/getlantern/lantern-box/tracker/admission"
)

// admissionInterval is how often the admission file is checked for changes.
const admissionInterval = 10 * time.Second

// admissionTicks returns the channel on which admission control is told to
// check the file again, and the function that ends it.
var admissionTicks = func() (ticks <-chan time.Time, stop func()) {
	ticker := time.NewTicker(admissionInterval)
	return ticker.C, ticker.Stop
}

// admissionFilePath returns the path of the admission file: the one the
// admission-file flag gives or, without it, admission.json next to the
// config file.
func admissionFilePath(flag, configPath string) string {
	if flag != "" {
		return flag
	}
	return filepath.Join(filepath.Dir(configPath), "admission.json")
}

// admissionSettings is the admission file's schema:
//
//	{"limits": {"enforce": true, "max_flows_per_device": 512},
//	 "overload": {"enabled": true}}
//
// A section left out keeps its default: limits that cap nothing, and a ladder
// that measures memory pressure without acting on it. So does a threshold
// left out, or left at zero: the settings hold what the file says, and the
// ladder puts its default in the place of a zero. The zero settings are the
// defaults.
type admissionSettings struct {
	Limits   admission.Limits    `json:"limits"`
	Overload overload.Thresholds `json:"overload"`
}

// parseAdmissionSettings rejects unknown fields: a misspelled cap would
// otherwise read as no cap. It rejects anything after the settings too: a
// file with more than one value in it was not written whole. And it rejects
// null, which says nothing and is not the same as a file that sets nothing.
func parseAdmissionSettings(content []byte) (admissionSettings, error) {
	// A threshold must not be given a value before the file is decoded
	// over it: the ladder derives the defaults of some thresholds from the
	// values of others, and could not tell a default from a value set.
	var s *admissionSettings
	dec := json.NewDecoder(bytes.NewReader(content))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&s); err != nil {
		return admissionSettings{}, err
	}
	if s == nil {
		return admissionSettings{}, errors.New("null in place of the settings")
	}
	if _, err := dec.Token(); err != io.EOF {
		return admissionSettings{}, errors.New("data after the settings")
	}
	if err := s.Limits.Validate(); err != nil {
		return admissionSettings{}, fmt.Errorf("limits: %w", err)
	}
	if err := s.Overload.Validate(); err != nil {
		return admissionSettings{}, fmt.Errorf("overload: %w", err)
	}
	return *s, nil
}

// admissionSource is the admission file as the process last read it. It
// outlives the boxes: the settings a reload starts its box with are the last
// valid ones the file held, also when the file has since become invalid or
// unreadable.
type admissionSource struct {
	path string

	mu       sync.Mutex
	read     bool              // whether content is what a read of the file gave
	content  []byte            // the file's content at that read; nil when it was absent
	settings admissionSettings // the last valid settings; the defaults when the file is absent
}

func newAdmissionSource(path string) *admissionSource {
	return &admissionSource{path: path}
}

// current reads the file if it can and returns the settings in force: the
// file's if they are valid, the defaults if it is absent, and otherwise those
// in force before.
func (f *admissionSource) current() admissionSettings {
	f.mu.Lock()
	defer f.mu.Unlock()
	content, err := os.ReadFile(f.path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		content = nil
	case err != nil:
		log.Warn("admission: reading ", f.path, ", keeping the settings in force: ", err)
		return f.settings
	}
	// bytes.Equal treats nil and empty as equal; an empty file must still be
	// told apart from a missing one.
	if f.read && bytes.Equal(content, f.content) && (content == nil) == (f.content == nil) {
		return f.settings
	}
	f.read, f.content = true, content
	if content == nil {
		f.settings = admissionSettings{}
		return f.settings
	}
	parsed, err := parseAdmissionSettings(content)
	if err != nil {
		log.Warn("admission: ignoring ", f.path, ", keeping the settings in force: ", err)
		return f.settings
	}
	f.settings = parsed
	return f.settings
}

// admissionLadder is what admission control needs of the overload ladder.
type admissionLadder interface {
	SetThresholds(overload.Thresholds)
	Run(ctx context.Context)
}

// newLadder builds the overload ladder that acts on a registry.
var newLadder = func(ctl overload.Controller, thresholds overload.Thresholds, logger log.ContextLogger) admissionLadder {
	return overload.New(ctl, thresholds, logger)
}

// admissionControl owns one box's flow registry and overload ladder, and
// keeps both in step with the admission file, which the host can rewrite
// while the proxy runs.
type admissionControl struct {
	file     *admissionSource
	registry *admission.Registry
	ladder   admissionLadder

	mu      sync.Mutex
	applied admissionSettings // what the registry and the ladder were last given
	done    sync.WaitGroup
}

// ladderRegistry is the registry as the overload ladder's controller: the
// ladder names the admit modes itself, so that it does not depend on the
// registry's package.
type ladderRegistry struct {
	*admission.Registry
}

func (r ladderRegistry) SetAdmitMode(mode overload.AdmitMode) {
	r.Registry.SetAdmitMode(registryAdmitMode(mode))
}

func registryAdmitMode(mode overload.AdmitMode) admission.AdmitMode {
	switch mode {
	case overload.AdmitByReplacement:
		return admission.AdmitByReplacement
	case overload.AdmitNone:
		return admission.AdmitNone
	default:
		return admission.AdmitAll
	}
}

// startAdmission applies the settings of file and then follows it until ctx
// is done. The registry it returns must be appended to the box's router.
//
// The registry does not stop with ctx, only in Close, after the ladder has:
// the registry closes the flows the ladder sheds on goroutines of its own,
// and a shed that finishes after those have stopped would close its flows on
// the ladder's goroutine, each for as long as its peer takes.
func startAdmission(ctx context.Context, file *admissionSource) *admissionControl {
	logger := log.StdLogger()
	registry := admission.New(context.WithoutCancel(ctx), admission.Limits{}, logger)
	a := &admissionControl{
		file:     file,
		registry: registry,
		// The zero thresholds are the defaults, as the zero limits are.
		ladder: newLadder(ladderRegistry{registry}, overload.Thresholds{}, logger),
	}
	a.check()
	a.done.Add(2)
	go func() {
		defer a.done.Done()
		a.ladder.Run(ctx)
	}()
	ticks, stop := admissionTicks()
	go func() {
		defer a.done.Done()
		defer stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticks:
				a.check()
			}
		}
	}()
	return a
}

// Close waits for the ladder and the file poll, which stop with the context
// startAdmission was given, and then stops the registry, which gives the
// closes of the flows it ended a few seconds to finish.
func (a *admissionControl) Close() {
	a.done.Wait()
	_ = a.registry.Close()
}

// check applies the file's settings if they are not the ones in force. An
// unreadable or invalid file keeps the settings in force, those of the box
// before this one if this box has not seen a valid file; a removed file
// restores the defaults.
func (a *admissionControl) check() {
	a.mu.Lock()
	defer a.mu.Unlock()
	settings := a.file.current()
	if settings == a.applied {
		return
	}
	a.applied = settings
	a.registry.SetLimits(settings.Limits)
	a.ladder.SetThresholds(settings.Overload)
	log.Info("admission: applied ", appliedSettings(settings))
}

// appliedSettings is settings as the log gives them when they are applied:
// the limits as the file has them, and the thresholds the ladder acts on,
// with each one the file leaves out at its default.
func appliedSettings(settings admissionSettings) string {
	settings.Overload = settings.Overload.WithDefaults()
	applied, _ := json.Marshal(settings)
	return string(applied)
}
