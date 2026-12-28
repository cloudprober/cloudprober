// Copyright 2025 The Cloudprober Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package web

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"time"
)

var (
	dateDirFormat        = regexp.MustCompile("[0-9]{4}-[0-9]{2}-[0-9]{2}")
	errInvalidQueryParam = errors.New("invalid query parameter")
)

const FailureMarkerFile = "cloudprober_probe_failed"

type DirEntry struct {
	Path    string
	ModTime time.Time
	Failed  bool
}

func containsFailureMarker(path string) bool {
	_, err := os.Stat(filepath.Join(path, FailureMarkerFile))
	if err == nil {
		return true
	}
	// Check in subdirectories
	subDirs, err := os.ReadDir(path)
	if err != nil {
		return false
	}
	for _, subDir := range subDirs {
		if subDir.IsDir() {
			_, err = os.Stat(filepath.Join(path, subDir.Name(), FailureMarkerFile))
			if err == nil {
				return true
			}
		}
	}
	return false
}

func getTimestampDirectories(root string, reqQuery url.Values, max int) ([]DirEntry, error) {
	startTime, endTime := time.Now().Add(-24*time.Hour), time.Now()

	if reqQuery.Has("startTime") {
		startTimeInt, err := strconv.ParseInt(reqQuery.Get("startTime"), 10, 64)
		if err != nil {
			return nil, fmt.Errorf("%w: startTime", errInvalidQueryParam)
		}
		startTime = time.UnixMilli(startTimeInt)
	}

	if reqQuery.Has("endTime") {
		endTimeInt, err := strconv.ParseInt(reqQuery.Get("endTime"), 10, 64)
		if err != nil {
			return nil, fmt.Errorf("%w: endTime", errInvalidQueryParam)
		}
		endTime = time.UnixMilli(endTimeInt)
	}

	failureOnly := false
	if reqQuery.Has("failureOnly") && reqQuery.Get("failureOnly") != "false" {
		failureOnly = true
	}

	var timestampDirs []DirEntry

	// Get first level directories (dates)
	dateDirs, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}

	for _, dateDir := range dateDirs {
		if !dateDir.IsDir() {
			continue
		}

		// Parse date directory name to get date
		dateStr := dateDir.Name()
		if !dateDirFormat.MatchString(dateStr) {
			continue
		}

		// Parse date directory name to get date in local timezone as we always
		// use local timezone for date directory names.
		dateDirTime, err := time.ParseInLocation("2006-01-02", dateStr, time.Local)
		if err != nil {
			continue
		}

		// Sort of a roundabout way to get date from time in current location.
		startTimeDate, _ := time.ParseInLocation("2006-01-02", startTime.Format("2006-01-02"), time.Local)
		endTimeDate, _ := time.ParseInLocation("2006-01-02", endTime.Format("2006-01-02"), time.Local)

		// Skip date directory if it's entirely outside the time range
		if !startTime.IsZero() && dateDirTime.Before(startTimeDate) {
			continue
		}
		if !endTime.IsZero() && dateDirTime.After(endTimeDate) {
			continue
		}

		datePath := filepath.Join(root, dateDir.Name())

		// Get second level directories (timestamps)
		tsDirs, err := os.ReadDir(datePath)
		if err != nil {
			return nil, err
		}

		for _, tsDir := range tsDirs {
			if !tsDir.IsDir() {
				continue
			}

			// Check if directory name is a valid Unix timestamp
			if _, err := strconv.ParseInt(tsDir.Name(), 10, 64); err != nil {
				continue
			}

			failed := containsFailureMarker(filepath.Join(datePath, tsDir.Name()))
			if failureOnly && !failed {
				continue
			}

			info, err := tsDir.Info()
			if err != nil {
				return nil, err
			}

			modTime := info.ModTime()

			// Check time bounds (zero time means no bound)
			if !startTime.IsZero() && modTime.Before(startTime) {
				continue
			}
			if !endTime.IsZero() && modTime.After(endTime) {
				continue
			}

			fullPath := filepath.Join(datePath, tsDir.Name())
			timestampDirs = append(timestampDirs, DirEntry{
				Path:    fullPath,
				ModTime: modTime,
				Failed:  failed,
			})
		}
	}

	// Sort directories by modification time in reverse chronological order
	sort.Slice(timestampDirs, func(i, j int) bool {
		return timestampDirs[i].ModTime.After(timestampDirs[j].ModTime)
	})

	// Apply max limit
	if max > 0 && len(timestampDirs) > max {
		timestampDirs = timestampDirs[:max]
	}

	return timestampDirs, nil
}
