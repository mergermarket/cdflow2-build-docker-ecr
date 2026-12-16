package app

import (
	"bufio"
	"fmt"
	"io"
	"regexp"
	"strings"

	"github.com/docker/docker/api"
)

var (
	fromInstruction = regexp.MustCompile(`(?i)^\s*FROM\s+(.+)$`)
	argInstruction  = regexp.MustCompile(`(?i)^\s*ARG\s+(.+)$`)
)

// fromImage is the image named by one FROM instruction.
type fromImage struct {
	// Ref is the image reference. When the FROM line uses ARG variables, it has been expanded with the ARG defaults.
	Ref string
	// Err is set when a variable could not be expanded, in which case Ref is the line as written.
	Err error
}

// parseFromImages returns the image of every FROM instruction in a Dockerfile that is not "scratch" or an earlier
// build stage.
//
// FROM lines can use variables declared by ARG instructions before the first FROM, for example
//
//	ARG NODE_VERSION=26.14.0
//	FROM registry.os.wiz.io/node:${NODE_VERSION}-r0 AS base
//
// These are expanded here, because the registry has to be known to log in to it. This plugin never passes
// --build-arg, so the defaults in the Dockerfile are the values Docker will use.
func parseFromImages(r io.Reader) []fromImage {
	var images []fromImage
	vars := map[string]string{}
	stages := map[string]bool{}
	seenFrom := false

	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		line := scanner.Text()

		if match := fromInstruction.FindStringSubmatch(line); match != nil {
			seenFrom = true
			fields := strings.Fields(match[1])
			for len(fields) > 0 && strings.HasPrefix(fields[0], "--") { // e.g. --platform=$BUILDPLATFORM
				fields = fields[1:]
			}
			if len(fields) == 0 {
				continue
			}
			if image, ok := resolveFrom(fields[0], vars, stages); ok {
				images = append(images, image)
			}
			if len(fields) >= 3 && strings.EqualFold(fields[1], "AS") {
				stages[strings.ToLower(fields[2])] = true
			}
			continue
		}

		// Only ARGs before the first FROM can be used in a FROM.
		if match := argInstruction.FindStringSubmatch(line); match != nil && !seenFrom {
			for _, declaration := range strings.Fields(match[1]) {
				name, value, hasValue := strings.Cut(declaration, "=")
				if !hasValue {
					continue // no default: only a --build-arg could set it
				}
				if expanded, err := expandVariables(unquote(value), vars); err == nil {
					vars[name] = expanded
				}
			}
		}
	}
	return images
}

// resolveFrom returns the image for the image named on a FROM line, or false if the line names no external image.
func resolveFrom(written string, vars map[string]string, stages map[string]bool) (fromImage, bool) {
	if stages[strings.ToLower(written)] {
		return fromImage{}, false
	}
	ref, err := expandVariables(written, vars)
	if err != nil {
		return fromImage{Ref: written, Err: err}, true
	}
	if ref == api.NoBaseImageSpecifier || stages[strings.ToLower(ref)] {
		return fromImage{}, false
	}
	return fromImage{Ref: ref}, true
}

func unquote(value string) string {
	if len(value) >= 2 && (value[0] == '"' || value[0] == '\'') && value[len(value)-1] == value[0] {
		return value[1 : len(value)-1]
	}
	return value
}

// expandVariables expands $NAME, ${NAME}, ${NAME:-word}, ${NAME-word}, ${NAME:+word} and ${NAME+word} the way Docker
// does in Dockerfile instructions. A variable with no value and no default is an error, since we cannot tell what
// Docker would use.
func expandVariables(s string, vars map[string]string) (string, error) {
	var out strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '$' || i+1 >= len(s) {
			out.WriteByte(s[i])
			continue
		}

		switch {
		case s[i+1] == '{':
			end := closingBrace(s, i+1)
			if end < 0 {
				return "", fmt.Errorf("unterminated ${ in %q", s)
			}
			value, err := expandBraced(s[i+2:end], vars)
			if err != nil {
				return "", err
			}
			out.WriteString(value)
			i = end

		case isNameStart(s[i+1]):
			end := i + 1
			for end < len(s) && isNameChar(s[end]) {
				end++
			}
			name := s[i+1 : end]
			value, ok := vars[name]
			if !ok {
				return "", fmt.Errorf("variable %s has no default value", name)
			}
			out.WriteString(value)
			i = end - 1

		default:
			out.WriteByte(s[i])
		}
	}
	return out.String(), nil
}

// expandBraced expands the inside of a ${...}.
func expandBraced(inner string, vars map[string]string) (string, error) {
	end := 0
	for end < len(inner) && isNameChar(inner[end]) {
		end++
	}
	name, modifier := inner[:end], inner[end:]
	if name == "" || !isNameStart(name[0]) {
		return "", fmt.Errorf("invalid variable name in ${%s}", inner)
	}

	value, set := vars[name]
	if modifier == "" {
		if !set {
			return "", fmt.Errorf("variable %s has no default value", name)
		}
		return value, nil
	}

	switch {
	case strings.HasPrefix(modifier, ":-"): // default if unset or empty
		if !set || value == "" {
			return expandVariables(modifier[2:], vars)
		}
	case strings.HasPrefix(modifier, "-"): // default if unset
		if !set {
			return expandVariables(modifier[1:], vars)
		}
	case strings.HasPrefix(modifier, ":+"): // alternative if set and not empty
		if set && value != "" {
			return expandVariables(modifier[2:], vars)
		}
		return "", nil
	case strings.HasPrefix(modifier, "+"): // alternative if set
		if set {
			return expandVariables(modifier[1:], vars)
		}
		return "", nil
	default:
		return "", fmt.Errorf("unsupported modifier in ${%s}", inner)
	}
	return value, nil
}

// closingBrace returns the index of the } that closes the { at s[open], or -1.
func closingBrace(s string, open int) int {
	depth := 0
	for i := open; i < len(s); i++ {
		switch s[i] {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func isNameStart(c byte) bool {
	return c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func isNameChar(c byte) bool {
	return isNameStart(c) || (c >= '0' && c <= '9')
}
