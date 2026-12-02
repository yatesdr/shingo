package main

import (
	"bufio"
	"bytes"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"

	"shingo/shared/scripts/internal/testset"
)

// baseEnv names the commit the base-reading rules compare against. Unset, the
// base is the merge base of HEAD and origin/main, as the test ledger's is.
const baseEnv = "REPOLINT_BASE"

// history is what the tree is compared with: the base, and for a list file the
// base does not hold, the first copy of it committed since the base.
type history interface {
	// name is the base's commit, or why there is none.
	name() (string, error)
	// oid is path's blob id at the base, or "" when the base lacks it.
	oid(path string) (string, error)
	// blobs returns the content of each blob id.
	blobs(oids []string) (map[string][]byte, error)
	// firstAdded is path's content at the first commit since the base that added
	// it; ok is false when no commit since the base did.
	firstAdded(path string) (data []byte, commit string, ok bool, err error)
}

// listFiles are the lists held to an earlier copy of themselves; their first
// copies are read in one git call.
var listFiles = []string{serialScopeFile, doorList, costListFile, backlogFile, scopeFile}

// blobID is git's id for content as a blob.
func blobID(data []byte) string {
	h := sha1.New()
	fmt.Fprintf(h, "blob %d\x00", len(data))
	h.Write(data)
	return hex.EncodeToString(h.Sum(nil))
}

// gitHistory reads the base from the repository at root.
type gitHistory struct {
	root, ref string // ref is baseEnv's value; "" for the merge base

	once sync.Once
	base string
	err  error

	treeOnce sync.Once
	tree     map[string]string // path -> blob id at the base
	treeErr  error

	addOnce sync.Once
	added   map[string][2]string // path -> commit, content
	addErr  error
}

// newHistory is the repository's history at root. It starts reading the base
// at once, beside the tree's own reads.
func newHistory(root string) history {
	g := &gitHistory{root: root, ref: os.Getenv(baseEnv)}
	go g.oid("")
	go g.firstAdded("")
	return g
}

func (g *gitHistory) name() (string, error) {
	g.once.Do(func() {
		g.base, g.err = testset.ResolveBase(g.root, g.ref)
		if g.err != nil {
			g.err = fmt.Errorf("%v; the rules that compare with the base cannot run without one", g.err)
		}
	})
	return g.base, g.err
}

func (g *gitHistory) oid(path string) (string, error) {
	g.treeOnce.Do(func() {
		base, err := g.name()
		if err != nil {
			g.treeErr = err
			return
		}
		out, err := git(g.root, nil, "ls-tree", "-r", "-z", "--full-tree", base)
		if err != nil {
			g.treeErr = err
			return
		}
		g.tree = map[string]string{}
		for _, rec := range strings.Split(string(out), "\x00") {
			head, p, ok := strings.Cut(rec, "\t")
			if f := strings.Fields(head); ok && len(f) == 3 && f[1] == "blob" {
				g.tree[p] = f[2]
			}
		}
	})
	return g.tree[path], g.treeErr
}

func (g *gitHistory) blobs(oids []string) (map[string][]byte, error) {
	out := map[string][]byte{}
	if len(oids) == 0 {
		return out, nil
	}
	cmd := exec.Command("git", "-C", g.root, "cat-file", "--batch")
	cmd.Stdin = strings.NewReader(strings.Join(oids, "\n") + "\n")
	raw, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git cat-file: %v", err)
	}
	r := bufio.NewReader(bytes.NewReader(raw))
	for _, o := range oids {
		head, err := r.ReadString('\n')
		f := strings.Fields(head)
		if err != nil || len(f) != 3 {
			return nil, fmt.Errorf("git cat-file: %s: bad header %q", o, head)
		}
		size, _ := strconv.Atoi(f[2])
		body := make([]byte, size+1) // the content and its trailing newline
		if _, err := io.ReadFull(r, body); err != nil {
			return nil, fmt.Errorf("git cat-file: %s: %v", o, err)
		}
		out[o] = body[:size]
	}
	return out, nil
}

func (g *gitHistory) firstAdded(path string) ([]byte, string, bool, error) {
	g.addOnce.Do(func() { g.added, g.addErr = g.readAdded() })
	if g.addErr != nil {
		return nil, "", false, g.addErr
	}
	a, ok := g.added[path]
	return []byte(a[1]), a[0], ok, nil
}

// readAdded finds, for each list file the base lacks, the oldest commit since
// the base that added it, and reads the file at that commit.
func (g *gitHistory) readAdded() (map[string][2]string, error) {
	base, err := g.name()
	if err != nil {
		return nil, err
	}
	out, err := git(g.root, nil, append([]string{"log", "--diff-filter=A", "--format=%x00%H", "--name-only", base + "..HEAD", "--"}, listFiles...)...)
	if err != nil {
		return nil, err
	}
	oldest := map[string]string{}
	for _, rec := range strings.Split(string(out), "\x00")[1:] {
		lines := strings.Split(strings.TrimSpace(rec), "\n")
		for _, p := range lines[1:] {
			oldest[strings.TrimSpace(p)] = lines[0] // newest first, so the last write is the oldest
		}
	}
	added := map[string][2]string{}
	for p, c := range oldest {
		got, err := testset.ReadAtBase(g.root, c, []string{p})
		if err != nil {
			return nil, err
		}
		if d, ok := got[p]; ok {
			added[p] = [2]string{c, string(d)}
		}
	}
	return added, nil
}

// memHistory is a base held in memory, for the rules' cases.
type memHistory struct {
	base  map[string]string    // path -> content at the base
	added map[string][2]string // list path -> commit, content where it was first added
	err   error
}

func (m *memHistory) name() (string, error) { return "base", m.err }

func (m *memHistory) oid(path string) (string, error) {
	if d, ok := m.base[path]; ok {
		return blobID([]byte(d)), m.err
	}
	return "", m.err
}

func (m *memHistory) blobs(oids []string) (map[string][]byte, error) {
	out := map[string][]byte{}
	for _, d := range m.base {
		out[blobID([]byte(d))] = []byte(d)
	}
	return out, m.err
}

func (m *memHistory) firstAdded(path string) ([]byte, string, bool, error) {
	a, ok := m.added[path]
	return []byte(a[1]), a[0], ok, m.err
}

// listReference is the copy of a list that the tree's copy is held to: the
// base's, else the first one committed since the base. ok is false when there
// is neither, as for a list not yet committed; from names the copy.
func listReference(t *tree, path string) (data []byte, from string, ok bool, err error) {
	o, err := t.hist.oid(path)
	if err != nil {
		return nil, "", false, err
	}
	if o != "" {
		got, err := t.hist.blobs([]string{o})
		base, _ := t.hist.name()
		return got[o], "the base " + short(base), err == nil, err
	}
	d, c, ok, err := t.hist.firstAdded(path)
	if err != nil || !ok {
		return nil, "", false, err
	}
	return d, "its first commit " + short(c), true, nil
}

// short is a commit's first 8 characters.
func short(c string) string {
	if len(c) > 8 {
		return c[:8]
	}
	return c
}
