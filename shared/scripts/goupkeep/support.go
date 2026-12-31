package main

import (
	"encoding/json"
	"fmt"
	"go/version"
	"io"
	"slices"
	"strings"
)

// Release is one row of go.dev's list.
type Release struct {
	Version string `json:"version"`
	Stable  bool   `json:"stable"`
}

// ReadReleases reads https://go.dev/dl/?mode=json&include=all, newest first. A
// name that has no place in the order is left out: the list keeps go1.9.2rc2.
func ReadReleases(in io.Reader) ([]Release, error) {
	var all []Release
	if err := json.NewDecoder(in).Decode(&all); err != nil {
		return nil, fmt.Errorf("%w: go.dev's list: %w", errInput, err)
	}
	all = slices.DeleteFunc(all, func(r Release) bool { return !version.IsValid(r.Version) })
	slices.SortFunc(all, func(a, b Release) int { return version.Compare(b.Version, a.Version) })
	return all, nil
}

// Support judges the go line. Go supports a minor until two newer ones are out
// (go.dev/doc/devel/release), so the two newest stable minors: any other is
// something to do. A newer patch, or a newer minor, is only said.
func Support(out io.Writer, goVersion string, releases []Release) (todo bool, err error) {
	var minors []string    // stable, newest first
	patch := goVersion     // the newest stable patch of goVersion's minor
	newest, have := "", "" // the newest stable release; goVersion as listed
	for _, r := range releases {
		if !r.Stable {
			continue
		}
		if newest == "" {
			newest = r.Version
		}
		if r.Version == goVersion {
			have = r.Version
		}
		lang := version.Lang(r.Version)
		if !slices.Contains(minors, lang) {
			minors = append(minors, lang)
		}
		if lang == version.Lang(goVersion) && version.Compare(r.Version, patch) > 0 {
			patch = r.Version
		}
	}
	if have == "" || len(minors) < 2 {
		return false, fmt.Errorf("%w: go.dev's list has %d stable minors and no release %s", errInput, len(minors), goVersion)
	}
	supported := minors[:2]
	if patch != goVersion {
		fmt.Fprintf(out, "NEWER %s is out, the go line is %s. Read its doc/godebug.md first: a patch can move a default\n", patch, goVersion)
	}
	if version.Compare(minors[0], version.Lang(goVersion)) > 0 {
		fmt.Fprintf(out, "NEWER %s is out, a newer minor than the go line's %s\n", newest, goVersion)
	}
	if !slices.Contains(supported, version.Lang(goVersion)) {
		fmt.Fprintf(out, "FAIL %s is out of support: no security fix reaches it. Go supports %s\n", version.Lang(goVersion), strings.Join(supported, " and "))
		return true, nil
	}
	fmt.Fprintf(out, "ok   %s is supported (Go supports %s)\n", goVersion, strings.Join(supported, " and "))
	return false, nil
}

// Next is the newest Go of a newer minor than goVersion's, a release candidate
// as much as a release, or "" when there is none.
func Next(goVersion string, releases []Release) string {
	if len(releases) > 0 && version.Compare(version.Lang(releases[0].Version), version.Lang(goVersion)) > 0 {
		return releases[0].Version
	}
	return ""
}
