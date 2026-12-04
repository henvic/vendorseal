package tui

import (
	"path"
	"strings"

	"github.com/henvic/vendorseal/internal/display"
	"github.com/henvic/vendorseal/internal/review"
)

// noteScopePath adds parent directories only when a basename is ambiguous.
func noteScopePath(files []review.Change, index int) string {
	file := files[index].Path
	start := strings.LastIndexByte(file, '/') + 1
	for i, other := range files {
		if i == index {
			continue
		}
		for start > 0 && (other.Path == file[start:] || strings.HasSuffix(other.Path, file[start-1:])) {
			start = strings.LastIndexByte(file[:start-1], '/') + 1
		}
	}
	return file[start:]
}

func noteFileHeading(file string, cols int) string {
	if cols <= 1 {
		return ""
	}
	dir, name := path.Split(display.Text(review.VendorRelative(file)))
	name = fitPath(name, cols-1, (cols-1)/2)
	room := cols - 1 - textCells(name)
	if textCells(dir) > room {
		// Keep whole trailing directory names when the full path won't fit.
		room -= textCells("…/")
		for dir != "" && textCells(dir) > room {
			_, dir, _ = strings.Cut(dir, "/")
		}
		if room >= 0 {
			dir = "…/" + dir
		}
	}
	return " " + dir + "\x1b[1m" + name + "\x1b[22m"
}

// fitPath keeps the tail visible. head reserves room for the beginning of
// a long basename; a directory can use the entire budget for its suffix.
func fitPath(s string, width, head int) string {
	if textCells(s) <= width {
		return s
	}
	room := width - runeCells('…')
	if room < 0 {
		return ""
	}
	prefix := clipText(s, min(head, room))
	return prefix + "…" + tailCells(s[len(prefix):], room-textCells(prefix))
}
