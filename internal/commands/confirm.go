package commands

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"strings"
)

// confirmYes writes question to out and reads one line from in. Only y or yes,
// in any case, is a yes. An empty line and the end of the input are not.
func confirmYes(in io.Reader, out io.Writer, question string) (bool, error) {
	_, err := fmt.Fprintf(out, "%s [y/N]: ", question)
	if err != nil {
		return false, fmt.Errorf("failed to write prompt: %w", err)
	}

	answer, err := bufio.NewReader(in).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return false, fmt.Errorf("failed to read the answer: %w", err)
	}

	answer = strings.TrimSpace(answer)

	return strings.EqualFold(answer, "y") || strings.EqualFold(answer, "yes"), nil
}
