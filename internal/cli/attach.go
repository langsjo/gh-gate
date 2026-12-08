package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/langsjo/gh-gate/internal/api"
)

type localFile struct {
	path  string
	name  string
	alt   string
	video bool
	info  os.FileInfo
	data  []byte
}

var videoExt = map[string]bool{".mp4": true, ".mov": true, ".webm": true}
var imageExt = map[string]bool{".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".webp": true, ".svg": true}

// splitFileArg splits FILE[#alt]. An existing path wins over the delimiter,
// since # is legal in file names.
func splitFileArg(arg string) (string, string) {
	if _, err := os.Stat(arg); err == nil {
		return arg, ""
	}
	for i := strings.LastIndex(arg, "#"); i > 0; i = strings.LastIndex(arg[:i], "#") {
		if _, err := os.Stat(arg[:i]); err == nil {
			return arg[:i], arg[i+1:]
		}
	}
	return arg, ""
}

func loadAttachments(args []string) ([]localFile, error) {
	if len(args) > 50 {
		return nil, fmt.Errorf("at most 50 attachments per request")
	}
	var out []localFile
	for _, arg := range args {
		path, alt := splitFileArg(arg)
		fi, err := os.Stat(path)
		if err != nil {
			return nil, err
		}
		if !fi.Mode().IsRegular() || fi.Size() == 0 {
			return nil, fmt.Errorf("%s: must be a non-empty regular file", path)
		}
		ext := strings.ToLower(filepath.Ext(path))
		if !imageExt[ext] && !videoExt[ext] {
			return nil, fmt.Errorf("%s: unsupported file type (png, jpg, gif, webp, svg, mp4, mov, webm)", path)
		}
		if videoExt[ext] && alt != "" {
			return nil, fmt.Errorf("%s: videos cannot have alt text", path)
		}
		for _, seen := range out {
			if os.SameFile(seen.info, fi) {
				return nil, fmt.Errorf("%s and %s are the same file", seen.path, path)
			}
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		base := filepath.Base(path)
		if alt == "" && !videoExt[ext] {
			alt = strings.ReplaceAll(strings.TrimSuffix(base, filepath.Ext(base)), ".", " ")
		}
		out = append(out, localFile{path: path, name: base, alt: alt, video: videoExt[ext], info: fi, data: data})
	}
	return out, nil
}

var altEscaper = strings.NewReplacer(`\`, `\\`, `[`, `\[`, `]`, `\]`, "\n", " ", "\r", " ")

// reLinkDest matches the destination of an inline Markdown link or image.
var reLinkDest = regexp.MustCompile(`\]\(\s*(<[^>\n]*>|[^\s()]+)(\s+"[^"\n]*")?\s*\)`)

// attachToBody points inline references to attached files at placeholders the
// gate replaces with asset URLs, and appends files the body does not
// reference. References inside code fences and code spans are left alone.
// Relative paths resolve against dir (the body file's directory) first, then
// the working directory.
func attachToBody(body, dir string, files []localFile) string {
	match := func(dest string) int {
		dest = strings.TrimSuffix(strings.TrimPrefix(dest, "<"), ">")
		if strings.Contains(dest, "://") || strings.HasPrefix(dest, "#") {
			return -1
		}
		var candidates []string
		if filepath.IsAbs(dest) {
			candidates = []string{dest}
		} else {
			if dir != "" {
				candidates = append(candidates, filepath.Join(dir, dest))
			}
			candidates = append(candidates, dest)
		}
		for _, c := range candidates {
			fi, err := os.Stat(c)
			if err != nil {
				continue
			}
			for i, f := range files {
				if os.SameFile(fi, f.info) {
					return i
				}
			}
		}
		return -1
	}
	used := make([]bool, len(files))
	rewrite := func(seg string) string {
		return reLinkDest.ReplaceAllStringFunc(seg, func(m string) string {
			sub := reLinkDest.FindStringSubmatch(m)
			i := match(sub[1])
			if i < 0 {
				return m
			}
			used[i] = true
			return "](" + api.AttachmentScheme + fmt.Sprint(i) + sub[2] + ")"
		})
	}
	var out []string
	fence := ""
	for _, line := range strings.Split(body, "\n") {
		trim := strings.TrimLeft(line, " ")
		if fence != "" {
			if strings.HasPrefix(trim, fence) {
				fence = ""
			}
			out = append(out, line)
			continue
		}
		if strings.HasPrefix(trim, "```") || strings.HasPrefix(trim, "~~~") {
			fence = trim[:3]
			out = append(out, line)
			continue
		}
		// Even-indexed parts are outside code spans.
		parts := strings.Split(line, "`")
		for i := 0; i < len(parts); i += 2 {
			if i == len(parts)-1 && len(parts)%2 == 0 {
				break
			}
			parts[i] = rewrite(parts[i])
		}
		out = append(out, strings.Join(parts, "`"))
	}
	body = strings.Join(out, "\n")
	for i, f := range files {
		if used[i] {
			continue
		}
		ref := api.AttachmentScheme + fmt.Sprint(i)
		if !f.video {
			ref = fmt.Sprintf("![%s](%s)", altEscaper.Replace(f.alt), ref)
		}
		if strings.TrimSpace(body) == "" {
			body = ref
		} else {
			body = strings.TrimRight(body, "\n") + "\n\n" + ref
		}
	}
	return body
}
