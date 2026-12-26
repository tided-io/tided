// Package skills holds the portable agent skills TIDED ships, embedded in the binary so
// `tided agent install` can write them without a checkout of this repository.
package skills

import (
	"embed"
	"sort"
)

//go:embed */SKILL.md
var files embed.FS

// Skill is one shipped skill: the directory name a harness loads it by and its SKILL.md.
type Skill struct {
	Name    string
	Content []byte
}

// All returns the shipped skills in name order.
func All() []Skill {
	entries, err := files.ReadDir(".")
	if err != nil {
		return nil
	}
	var out []Skill
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		b, err := files.ReadFile(e.Name() + "/SKILL.md")
		if err != nil {
			continue
		}
		out = append(out, Skill{Name: e.Name(), Content: b})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}
