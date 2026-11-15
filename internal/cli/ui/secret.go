package ui

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"strings"

	"golang.org/x/term"
)

var errSecretPromptRequiresTerminal = errors.New("secret prompt requires a terminal")

// IsTerminalInput reports whether reader is a terminal file.
func IsTerminalInput(input io.Reader) bool {
	file, ok := input.(interface{ Fd() uintptr })
	return ok && term.IsTerminal(int(file.Fd()))
}

// ReadSecret reads concealed input from a terminal and writes only the prompt
// and line ending to output.
func ReadSecret(prompt string, input io.Reader, output io.Writer) ([]byte, error) {
	file, ok := input.(interface{ Fd() uintptr })
	if !ok || !IsTerminalInput(input) {
		return nil, errSecretPromptRequiresTerminal
	}
	if _, err := fmt.Fprint(output, prompt); err != nil {
		return nil, fmt.Errorf("write secret prompt: %w", err)
	}
	value, err := term.ReadPassword(int(file.Fd()))
	if _, writeErr := fmt.Fprintln(output); writeErr != nil {
		return nil, fmt.Errorf("write secret prompt line ending: %w", writeErr)
	}
	if err != nil {
		return nil, fmt.Errorf("read concealed secret input: %w", err)
	}
	return value, nil
}

// Confirm asks for an explicit yes/no response using terminal input.
func Confirm(prompt string, input io.Reader, output io.Writer) (bool, error) {
	if !IsTerminalInput(input) {
		return false, errSecretPromptRequiresTerminal
	}
	if _, err := fmt.Fprint(output, prompt); err != nil {
		return false, fmt.Errorf("write confirmation prompt: %w", err)
	}
	response, err := bufio.NewReader(input).ReadString('\n')
	if err != nil && err != io.EOF {
		return false, fmt.Errorf("read confirmation response: %w", err)
	}
	answer := strings.ToLower(strings.TrimSpace(response))
	return answer == "y" || answer == "yes", nil
}
