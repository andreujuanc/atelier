package workspace

import (
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/andreujuanc/atelier/internal/harness"
)

// AgentsFile is the file, in a workspace's state directory, that records
// the agent CLIs the user chose for it (the selector's n, `atl workspace
// new`): its setup preselects them when the task image is (re)built.
const AgentsFile = "agents"

// SaveAgents records names (harness names) in stateDir's AgentsFile, as
// one line of names separated by commas, made if missing.
func SaveAgents(stateDir string, names []harness.Name) error {
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		return err
	}
	s := make([]string, len(names))
	for i, n := range names {
		s[i] = string(n)
	}
	path := filepath.Join(stateDir, AgentsFile)
	tmp, err := os.CreateTemp(stateDir, AgentsFile+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // a no-op once renamed
	_, err = tmp.WriteString(strings.Join(s, ",") + "\n")
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// Agents returns the agent CLIs recorded in stateDir's AgentsFile, in
// harness.All's order; nil when there is no record. Names that are not a
// harness are left out.
func Agents(stateDir string) []harness.Name {
	data, err := os.ReadFile(filepath.Join(stateDir, AgentsFile))
	if err != nil {
		return nil
	}
	var seen []harness.Name
	for _, part := range strings.FieldsFunc(string(data), func(r rune) bool { return r == ',' || r == ' ' || r == '\t' || r == '\n' || r == '\r' }) {
		if h, err := harness.Get(part); err == nil {
			seen = append(seen, h.Name())
		}
	}
	var out []harness.Name
	for _, h := range harness.All() {
		if slices.Contains(seen, h.Name()) {
			out = append(out, h.Name())
		}
	}
	return out
}
