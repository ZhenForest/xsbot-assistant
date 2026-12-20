package main

import (
	"bytes"
	"errors"
	"net/http"
	"path"
	"strings"
)

// https://developers.openai.com/api/docs/guides/file-inputs#full-list-of-accepted-file-types
// Use stable MIME values across hosts. The OS registry may have unrelated
// associations for source files (.ts, .go, .pl, etc.).
var responseTextTypes = map[string]string{
	".csv": "text/csv", ".tsv": "text/tsv", ".iif": "text/x-iif",
	".txt": "text/plain", ".text": "text/plain", ".log": "text/plain", ".list": "text/plain",
	".conf": "text/plain", ".dic": "text/plain", ".def": "text/plain", ".in": "text/plain", ".bat": "text/plain",
	".md": "text/markdown", ".markdown": "text/markdown", ".rst": "text/x-rst",
	".htm": "text/html", ".html": "text/html", ".xml": "text/xml", ".css": "text/css",
	".eml": "message/rfc822", ".mime": "message/rfc822", ".mht": "message/rfc822", ".mhtml": "message/rfc822", ".nws": "message/rfc822",
	".ics": "text/calendar", ".ifb": "text/calendar", ".srt": "text/srt", ".vtt": "text/vtt", ".vcf": "text/x-vcard",
	".json": "application/json", ".jsonl": "application/x-ndjson", ".ndjson": "application/x-ndjson", ".json5": "application/json5",
	".yml": "application/yaml", ".yaml": "application/yaml", ".toml": "application/toml", ".ini": "text/x-ini", ".properties": "text/x-properties",
	".asm": "text/x-asm", ".s": "text/x-asm", ".c": "text/x-c", ".h": "text/x-c",
	".cc": "text/x-c++", ".hh": "text/x-c++", ".cpp": "text/x-c++", ".hpp": "text/x-c++", ".cxx": "text/x-c++",
	".js": "text/javascript", ".mjs": "text/javascript", ".cjs": "text/javascript", ".ts": "text/x-typescript", ".jsx": "text/jsx", ".tsx": "text/tsx",
	".py": "text/x-python", ".go": "text/x-go", ".java": "text/x-java", ".rs": "text/x-rust", ".sql": "text/x-sql",
	".pl": "text/x-perl", ".sh": "text/x-sh", ".bash": "text/x-bash", ".ksh": "text/x-shellscript", ".zsh": "text/x-zsh",
	".php": "text/x-php", ".rb": "text/x-ruby", ".tex": "text/x-tex", ".cs": "text/x-csharp",
	".scala": "text/x-scala", ".kt": "text/x-kotlin", ".kts": "text/x-kotlin", ".swift": "text/x-swift",
	".lua": "text/x-lua", ".r": "text/x-r", ".jl": "text/x-julia", ".m": "text/x-objectivec", ".mm": "text/x-objectivec++",
	".erl": "text/x-erlang", ".ex": "text/x-elixir", ".exs": "text/x-elixir", ".hs": "text/x-haskell",
	".clj": "text/x-clojure", ".groovy": "text/x-groovy", ".dart": "text/x-dart", ".awk": "text/x-awk",
	".hbs": "text/x-handlebars", ".handlebars": "text/x-handlebars", ".mustache": "text/x-mustache", ".ejs": "text/x-ejs",
	".j2": "text/x-jinja2", ".jinja2": "text/x-jinja2", ".liquid": "text/x-liquid", ".erb": "text/x-erb", ".twig": "text/x-twig",
	".pug": "text/x-pug", ".jade": "text/x-jade", ".tmpl": "text/x-tmpl", ".cmake": "text/x-cmake", ".dockerfile": "text/x-dockerfile",
	".gradle": "text/x-gradle", ".proto": "text/x-protobuf", ".sass": "text/x-sass", ".scss": "text/x-scss", ".less": "text/x-less",
	".hcl": "text/x-hcl", ".tf": "text/x-terraform", ".graphql": "application/graphql", ".gql": "application/graphql", ".astro": "text/x-astro",
	".diff": "text/x-diff", ".patch": "text/x-patch", ".ps1": "application/x-powershell", ".vbs": "text/vbscript", ".lisp": "text/x-lisp",
	".mk":   "text/x-makefile",
	".gdoc": "application/vnd.google-apps.document", ".gsheet": "application/vnd.google-apps.spreadsheet", ".gslides": "application/vnd.google-apps.presentation",
}

var responseDocumentTypes = map[string]string{
	".pdf": "application/pdf", ".rtf": "application/rtf", ".odt": "application/vnd.oasis.opendocument.text",
	".pages": "application/vnd.apple.pages", ".key": "application/vnd.apple.keynote",
	".docx": "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
	".pptx": "application/vnd.openxmlformats-officedocument.presentationml.presentation",
	".xlsx": "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
}

func legacyOfficeMIME(ext string) string {
	switch ext {
	case ".doc", ".dot":
		return "application/msword"
	case ".pot", ".ppa", ".pps", ".ppt", ".pwz", ".wiz":
		return "application/vnd.ms-powerpoint"
	case ".xla", ".xlb", ".xlc", ".xlm", ".xls", ".xlt", ".xlw":
		return "application/vnd.ms-excel"
	}
	return ""
}

func responseDocument(name string, data []byte) (filename, mime string) {
	ext := strings.ToLower(path.Ext(name))
	detected := http.DetectContentType(data)
	var actual string
	switch {
	case detected == "application/pdf":
		actual = ".pdf"
	case bytes.HasPrefix(bytes.TrimSpace(data), []byte("{\\rtf")):
		actual = ".rtf"
	case detected == "application/zip":
		actual = zipAttachmentExtension(data)
		if actual == ".iwork" && (ext == ".pages" || ext == ".key") {
			actual = ext
		}
	case bytes.HasPrefix(data, []byte("\xd0\xcf\x11\xe0\xa1\xb1\x1a\xe1")):
		return name, legacyOfficeMIME(ext)
	case isTextAttachment(data, detected):
		switch strings.ToLower(name) {
		case "makefile", "gnumakefile":
			return name, "text/x-makefile"
		case "dockerfile":
			return name, "text/x-dockerfile"
		case "cmakelists.txt":
			return name, "text/x-cmake"
		}
		if mime = responseTextTypes[ext]; mime != "" {
			return name, mime
		}
		// Unknown, genuinely textual attachments still work as plain text.
		return responseFilename(name, ".txt"), "text/plain"
	}
	if mime = responseDocumentTypes[actual]; mime != "" {
		return responseFilename(name, actual), mime
	}
	return "", ""
}

func responseFilename(name, ext string) string {
	if strings.EqualFold(path.Ext(name), ext) {
		return name
	}
	return firstNonempty(strings.TrimSuffix(name, path.Ext(name)), "document") + ext
}

// Count frames by walking GIF blocks. Decoding every frame would let a small
// compressed file force an unbounded allocation before the request.
func checkStaticGIF(b []byte) error {
	invalid := errors.New("invalid_image_format")
	if len(b) < 13 {
		return invalid
	}
	tableSize := func(flags byte) int {
		if flags&0x80 == 0 {
			return 0
		}
		return 3 << ((flags & 7) + 1)
	}
	seen := false
	for i := 13 + tableSize(b[10]); i < len(b); {
		switch b[i] {
		case 0x3b:
			if !seen {
				return invalid
			}
			return nil
		case 0x21:
			i += 2 // extension and label
		case 0x2c:
			if seen {
				return errors.New("animated_gif")
			}
			if len(b)-i < 10 {
				return invalid
			}
			seen = true
			i += 10 + tableSize(b[i+9]) + 1 // descriptor, local palette, LZW code size
		default:
			return invalid
		}
		for i < len(b) {
			n := int(b[i])
			i += 1 + n
			if n == 0 {
				break
			}
		}
	}
	return invalid
}
