package api

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"unicode/utf8"
)

// lineMax bounds one line of a streamed command's output, in bytes. What is
// past it is counted and dropped (a script that prints a whole file as one
// line), and the line says so.
const lineMax = 1 << 20

// readTerminalLines reads a command's output to its end the way a terminal
// shows it, for a page and an API that show text. A line ends at a newline; a
// carriage return starts it over, as progress meters do. shown gets each state
// of a line as soon as it ends (so not a prompt, which waits on its line), final each finished line as it ended up,
// empty ones included. Both without terminal codes (plainText). A line over
// lineMax is cut, and reading goes on: jj blocks on a full pipe and dies on a
// closed one.
func readTerminalLines(r io.Reader, shown, final func(string)) error {
	br := bufio.NewReaderSize(r, 64*1024)
	var buf []byte
	cut := 0 // bytes of this line past lineMax
	take := func() string {
		text := plainText(string(buf))
		if cut > 0 {
			text += fmt.Sprintf("… [line cut here: %d more bytes]", cut)
		}
		buf, cut = buf[:0], 0
		return text
	}
	var last string // the line's previous state, which a carriage return ended
	redrawn := false
	end := func() {
		// "text\r\n" is one state, not a second, empty one.
		if text := take(); text != "" || !redrawn {
			shown(text)
			last = text
		}
		final(last)
		last, redrawn = "", false
	}
	for {
		c, err := br.ReadByte()
		if err != nil {
			if len(buf) > 0 || redrawn {
				end()
			}
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		switch {
		case c == '\n':
			end()
		case c == '\r':
			if text := take(); text != "" {
				shown(text)
				last, redrawn = text, true
			}
		case cut == 0 && len(buf) < lineMax:
			buf = append(buf, c)
		default:
			if cut == 0 && !utf8.RuneStart(c) { // don't leave half a character
				for n := len(buf) - 1; n >= 0 && n >= len(buf)-utf8.UTFMax; n-- {
					if utf8.RuneStart(buf[n]) {
						cut += len(buf) - n
						buf = buf[:n]
						break
					}
				}
			}
			cut++
		}
	}
}

// terminalCodes matches the escape sequences programs print: colours and
// cursor moves (CSI), titles and links (OSC, to its terminator or the line's
// end), device strings, and the short ones; then any other control character
// but tab.
var terminalCodes = regexp.MustCompile(`\x1b\[[0-?]*[ -/]*[@-~]` +
	`|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)?` +
	`|\x1b[PX^_][^\x1b]*(?:\x1b\\)?` +
	`|\x1b[ -/]*[0-~]` +
	`|[\x00-\x08\x0a-\x1f\x7f]`)

// plainText is s without terminal codes.
func plainText(s string) string {
	if strings.IndexFunc(s, func(r rune) bool { return r < ' ' && r != '\t' || r == 0x7f }) < 0 {
		return s
	}
	return terminalCodes.ReplaceAllString(s, "")
}
