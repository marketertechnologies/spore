package talk

import (
	"os"
	"path/filepath"
	"strings"
)

// mountInfo is a variable so tests can stand in a fixture.
var mountInfo = "/proc/self/mountinfo"

// masked reports whether a sandbox covers the settings file at path. A
// sandbox hides spore's config dir behind an empty mount, so a missing
// file there says nothing about the host. A mask is a tmpfs or
// /dev/null mounted on the file, its dir, or spore's config dir; a
// bind mount of real storage does not count.
func masked(path string) bool {
	b, err := os.ReadFile(mountInfo)
	if err != nil {
		return false
	}
	presence := filepath.Dir(path)
	covered := map[string]bool{}
	for _, p := range []string{path, presence, filepath.Dir(presence)} {
		covered[p] = true
		if real, err := filepath.EvalSymlinks(p); err == nil {
			covered[real] = true
		}
	}
	unescape := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)
	for _, line := range strings.Split(string(b), "\n") {
		before, after, ok := strings.Cut(line, " - ")
		if !ok {
			continue
		}
		mount, super := strings.Fields(before), strings.Fields(after)
		if len(mount) < 5 || len(super) < 1 || !covered[unescape.Replace(mount[4])] {
			continue
		}
		if super[0] == "tmpfs" || mount[3] == "/null" {
			return true
		}
	}
	return false
}
