package resource

import (
	"strings"

	"github.com/andreujuanc/atelier/internal/sandbox"
)

// minPrefix is the shortest ID prefix Find takes: docker's short IDs.
const minPrefix = 12

// Find returns the objects of inv that ref names, of kind (any when ""),
// each once (an image under several tasks is the first task's Object): by
// full ID ("sha256:" optional for an image), else by name or, for an
// image, a tag as dockerd reads it (sandbox.SameImage), else by an ID
// prefix of 12 or more hex digits. The first of these that names any
// object decides. More than one object means ref is ambiguous: a name
// two kinds share, which kind settles, or a prefix of several IDs. Only
// objects of inv are found: nothing outside the workspace's tasks and
// Shared.
func (inv Inventory) Find(ref string, kind Kind) []Object {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return nil
	}
	var all []Object
	seen := map[Kind]map[string]bool{}
	add := func(o Object) {
		if kind != "" && o.Kind != kind {
			return
		}
		if seen[o.Kind] == nil {
			seen[o.Kind] = map[string]bool{}
		}
		if !seen[o.Kind][o.ID] {
			seen[o.Kind][o.ID] = true
			all = append(all, o)
		}
	}
	for _, tr := range inv.Tasks {
		for _, o := range tr.Objects {
			add(o)
		}
	}
	for _, o := range inv.Shared {
		add(o)
	}
	bare := func(id string) string { return strings.TrimPrefix(id, "sha256:") }
	hex := len(bare(ref)) >= minPrefix && strings.Trim(strings.ToLower(bare(ref)), "0123456789abcdef") == ""
	for _, match := range []func(Object) bool{
		func(o Object) bool { return o.ID == ref || (o.Kind == KindImage && bare(o.ID) == bare(ref)) },
		func(o Object) bool {
			if o.Kind == KindImage {
				for _, r := range o.Refs {
					if r == ref || sandbox.SameImage(r, ref) {
						return true
					}
				}
				return false
			}
			return o.Name == ref || strings.TrimPrefix(ref, "/") == o.Name
		},
		func(o Object) bool {
			return hex && o.Kind != KindWorktree && strings.HasPrefix(bare(o.ID), strings.ToLower(bare(ref)))
		},
	} {
		var found []Object
		for _, o := range all {
			if match(o) {
				found = append(found, o)
			}
		}
		if len(found) > 0 {
			return found
		}
	}
	return nil
}
