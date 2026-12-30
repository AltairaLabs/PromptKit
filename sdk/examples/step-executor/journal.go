package main

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/steps"
)

// Journal is what outlives every process: a directory with one folder for each
// attempt at a step, named after its key (folder).
//
//	runs/<run>.json              what the run was started with
//	attempts/<key>/request.json  it was begun, or handed to the workers
//	attempts/<key>/claim.json    a worker took it
//	attempts/<key>/result.json   what it came to
//	clocks/<key>.json            when the clock of a step with a timeout started
//
// Every file is written whole and once: whoever writes one first wins, and the rest
// are told what it says. A database table with a unique key does the same.
type Journal struct{ dir string }

// Attempt is an attempt as it was begun.
type Attempt struct {
	Request  *steps.Request `json:"request"`
	OnWorker bool           `json:"on_worker"`
}

const (
	requestFile = "request.json"
	claimFile   = "claim.json"
	resultFile  = "result.json"

	dirMode = 0o750
)

func (j *Journal) attempt(key, file string) string {
	return filepath.Join(j.dir, "attempts", folder(key), file)
}

// folder is a file name for a key, which can hold any text of a run's input, at any
// length. A hash tells apart what a file system may not, such as "API" and "api".
func folder(key string) string {
	const readable, hashed = 60, 8
	name := strings.Map(func(r rune) rune {
		if r == '-' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' {
			return r
		}
		return '_'
	}, key)
	hash := sha256.Sum256([]byte(key))
	return fmt.Sprintf("%.*s-%x", readable, name, hash[:hashed])
}

// Input keeps what a run is started with, and returns what it was first started with.
func (j *Journal) Input(run, input string) (string, error) {
	path := filepath.Join(j.dir, "runs", folder(run)+".json")
	if wrote, err := writeOnce(path, input); err != nil || wrote {
		return input, err
	}
	var first string
	_, err := read(path, &first)
	return first, err
}

// Started returns what a run was started with.
func (j *Journal) Started(run string) (string, error) {
	var input string
	found, err := read(filepath.Join(j.dir, "runs", folder(run)+".json"), &input)
	if err == nil && !found {
		err = fmt.Errorf("%s was not started", run)
	}
	return input, err
}

// Begin records that an attempt begins. For one that had begun before, it returns that
// as it was.
func (j *Journal) Begin(a *Attempt) (before *Attempt, err error) {
	path := j.attempt(a.Request.Key, requestFile)
	if wrote, err := writeOnce(path, a); err != nil || wrote {
		return nil, err
	}
	before = &Attempt{}
	_, err = read(path, before)
	return before, err
}

// Begun reports whether an attempt was begun.
func (j *Journal) Begun(key string) (bool, error) {
	return read(j.attempt(key, requestFile), &Attempt{})
}

// Result returns what an attempt came to, nil when it has not ended.
func (j *Journal) Result(key string) (*steps.Result, error) {
	var result steps.Result
	found, err := read(j.attempt(key, resultFile), &result)
	if !found {
		return nil, err
	}
	return &result, nil
}

// Record keeps what an attempt came to, and returns what is on record: an attempt
// ends once.
func (j *Journal) Record(key string, result *steps.Result) (*steps.Result, error) {
	wrote, err := writeOnce(j.attempt(key, resultFile), result)
	if err != nil || wrote {
		return result, err
	}
	return j.Result(key)
}

// Claim gives an attempt to a worker, and reports whether that worker got it.
func (j *Journal) Claim(key, worker string) (bool, error) {
	return writeOnce(j.attempt(key, claimFile), worker)
}

// Clock returns when a step's clock started: now, the first time it is asked.
func (j *Journal) Clock(run, step string, now time.Time) (time.Time, error) {
	path := filepath.Join(j.dir, "clocks", folder(run+"/"+step)+".json")
	if wrote, err := writeOnce(path, now); err != nil || wrote {
		return now, err
	}
	var started time.Time
	_, err := read(path, &started)
	return started, err
}

// OnWorkers returns the attempts handed to the workers that have not ended, with the
// worker that took each, "" when none has.
func (j *Journal) OnWorkers() (map[string]string, error) {
	requests, err := filepath.Glob(filepath.Join(j.dir, "attempts", "*", requestFile))
	if err != nil {
		return nil, err
	}
	open := map[string]string{}
	for _, path := range requests {
		var a Attempt
		if _, err := read(path, &a); err != nil {
			return nil, err
		}
		if !a.OnWorker {
			continue
		}
		key := a.Request.Key
		if result, err := j.Result(key); err != nil {
			return nil, err
		} else if result != nil {
			continue
		}
		var worker string
		if _, err := read(j.attempt(key, claimFile), &worker); err != nil {
			return nil, err
		}
		open[key] = worker
	}
	return open, nil
}

// Request returns the request of an attempt that was begun.
func (j *Journal) Request(key string) (*steps.Request, error) {
	var a Attempt
	if found, err := read(j.attempt(key, requestFile), &a); err != nil || !found {
		return nil, errors.Join(err, fmt.Errorf("attempt %q was not begun", key))
	}
	return a.Request, nil
}

func read(path string, into any) (found bool, err error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, json.Unmarshal(raw, into)
}

// afterWrite is called after each write. The tests end the process there.
var afterWrite = func() {}

// writeOnce writes a file that does not exist yet, whole or not at all, and reports
// whether it did. A link, unlike a rename, does not replace a file.
func writeOnce(path string, value any) (wrote bool, err error) {
	raw, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return false, err
	}
	if err := os.MkdirAll(filepath.Dir(path), dirMode); err != nil {
		return false, err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".new-*")
	if err != nil {
		return false, err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	_, err = tmp.Write(raw)
	if err := errors.Join(err, tmp.Sync(), tmp.Close()); err != nil {
		return false, err
	}
	if err := os.Link(tmp.Name(), path); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return false, nil
		}
		return false, err
	}
	afterWrite()
	return true, nil
}
