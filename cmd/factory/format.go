// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// Sizes are read and shown as web/src/format.ts does.

// unknown is shown for what isn't known, which is never the same as 0.
const unknown = "—"

var (
	units    = []string{"B", "KiB", "MiB", "GiB", "TiB", "PiB"}
	sizeText = regexp.MustCompile(`(?i)^\s*(\d+(?:\.\d+)?)\s*([kmgtp]?i?b?)\s*$`)
)

const largestSize = 1<<53 - 1 // that the web UI can count to

func formatBytes(n int64) string {
	v, unit := float64(n), 0
	for v >= 1024 && unit < len(units)-1 {
		v /= 1024
		unit++
	}
	digits := 1
	if v < 10 {
		digits = 2
	}
	text := strconv.FormatFloat(v, 'f', digits, 64)
	return strings.TrimRight(strings.TrimRight(text, "0"), ".") + " " + units[unit]
}

// parseBytes returns the bytes that a text such as "10GiB" means.
func parseBytes(text string) (int64, error) {
	bad := errors.New("enter a size, such as 500MiB or 10GiB")
	m := sizeText.FindStringSubmatch(text)
	if m == nil {
		return 0, bad
	}
	n, err := strconv.ParseFloat(m[1], 64)
	if err != nil {
		return 0, bad
	}
	power := 0
	if m[2] != "" {
		power = max(strings.Index("bkmgtp", strings.ToLower(m[2][:1])), 0)
	}
	n = math.Round(n * math.Pow(1024, float64(power)))
	if n > largestSize {
		return 0, bad
	}
	return int64(n), nil
}

func formatTime(t time.Time) string {
	if t.IsZero() {
		return unknown
	}
	return t.Local().Format("2006-01-02 15:04 MST")
}

// printable keeps a text that someone else chose in its cell and out of the
// terminal's controls.
func printable(text string) string {
	if text == "" {
		return unknown
	}
	return strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return ' '
	}, text)
}
