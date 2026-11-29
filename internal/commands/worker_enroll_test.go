package commands

import (
	"bytes"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// The root steps refuse to run without root, before they read anything.
func TestWorkerEnroll_RootStepsNeedRoot(t *testing.T) {
	t.Parallel()

	if os.Geteuid() == 0 {
		t.Skip("the test runs as root, so the refusal can't be seen")
	}

	for _, args := range [][]string{
		{"enroll", "prepare"},
		{"enroll", "prepare", "--start"},
		{"enroll", "install"},
		{"enroll", "configure", "https://console.example.com/"},
		{"enroll", "configure", "--from-await"},
		{"enroll", "await", "--url", "https://console.example.com/x", "--ca-file", "/nonexistent"},
	} {
		cmd := NewWorkerCmd()
		cmd.SetArgs(args)
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})

		require.ErrorIs(t, cmd.Execute(), errNotRoot, args)
	}
}

// Configure and await refuse a wrong use before they check for root.
func TestWorkerEnroll_RefusesAWrongUse(t *testing.T) {
	t.Parallel()

	for _, args := range [][]string{
		{"enroll", "configure"},
		{"enroll", "configure", "--from-await", "https://console.example.com/"},
		{"enroll", "await"},
		{"enroll", "await", "--url", "https://console.example.com/x"},
	} {
		cmd := NewWorkerCmd()
		cmd.SetArgs(args)
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})

		err := cmd.Execute()
		require.Error(t, err, args)
		require.NotErrorIs(t, err, errNotRoot, args)
	}
}

func TestWorkerEnroll_ReadToken(t *testing.T) {
	t.Parallel()

	token, err := readToken(strings.NewReader("  tok-123\nignored\n"))
	require.NoError(t, err)
	require.Equal(t, "tok-123", token)

	_, err = readToken(strings.NewReader("\n"))
	require.Error(t, err)
}
