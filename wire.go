package main

import (
	"bufio"
	"bytes"
	"io"
)

const eol = "\r\n"

// streamMessage emits canonical POP3 lines from MIME bytes. A negative body
// limit emits the full message. The returned size excludes dot stuffing.
func streamMessage(w io.Writer, input io.Reader, bodyLimit int, stuffDots bool) (int64, error) {
	r := bufio.NewReader(input)
	var octets int64
	var lineStarted, pendingCR, inBody bool
	for {
		part, err := r.ReadSlice('\n')
		atEOF := err == io.EOF
		if err != nil && err != bufio.ErrBufferFull && !atEOF {
			return octets, err
		}
		if len(part) == 0 && !lineStarted {
			return octets, nil
		}
		if !lineStarted && stuffDots && len(part) != 0 && part[0] == '.' {
			if _, err := io.WriteString(w, "."); err != nil {
				return octets, err
			}
		}

		endOfLine := err == nil || atEOF
		if err == nil {
			part = part[:len(part)-1]
		}
		if pendingCR && (err != nil || len(part) != 0) {
			if _, err := io.WriteString(w, "\r"); err != nil {
				return octets, err
			}
			octets++
		}
		blankLine := !lineStarted && (len(part) == 0 || (err == nil && bytes.Equal(part, []byte{'\r'})))
		pendingCR = false
		if len(part) != 0 && part[len(part)-1] == '\r' && !atEOF {
			part = part[:len(part)-1]
			pendingCR = !endOfLine
		}
		n, err := w.Write(part)
		octets += int64(n)
		if err != nil {
			return octets, err
		}
		if !endOfLine {
			lineStarted = true
			continue
		}
		lineStarted = false
		if _, err := io.WriteString(w, eol); err != nil {
			return octets, err
		}
		octets += int64(len(eol))
		if inBody && bodyLimit > 0 {
			bodyLimit--
		}
		inBody = inBody || blankLine
		if atEOF || (inBody && bodyLimit == 0) {
			return octets, nil
		}
	}
}
