package app

import (
	"reflect"
	"strings"
	"testing"
)

const wizDigest = "sha256:01efebfac2cd9206376087f24c1cf0e3ff7facac7b866a92f2cf3d2867c145c0"

func TestParseFromImages(t *testing.T) {
	tests := []struct {
		name       string
		dockerfile string
		want       []string // refs, in order
		wantErrors []bool   // whether each image has an expansion error; nil means none do
	}{
		{
			name:       "literal reference",
			dockerfile: "FROM registry.os.wiz.io/node:26.14.0-r0@" + wizDigest + " AS base\n",
			want:       []string{"registry.os.wiz.io/node:26.14.0-r0@" + wizDigest},
		},
		{
			name: "ARG in the tag, as in ads-service",
			dockerfile: "ARG NODE_VERSION=26.14.0\n" +
				"FROM registry.os.wiz.io/node:${NODE_VERSION}-r0@" + wizDigest + " AS base\n",
			want: []string{"registry.os.wiz.io/node:26.14.0-r0@" + wizDigest},
		},
		{
			name: "two ARGs, unbraced form, Docker Hub",
			dockerfile: "# syntax=docker/dockerfile:1\n\n" +
				"ARG NODE_VERSION=26.13.0\nARG DEBIAN_VERSION=trixie\n" +
				"FROM node:${NODE_VERSION}-$DEBIAN_VERSION-slim AS base\n",
			want: []string{"node:26.13.0-trixie-slim"},
		},
		{
			name:       "ARG for the registry",
			dockerfile: "ARG REGISTRY=registry.os.wiz.io\nFROM ${REGISTRY}/node:26.14.0-r0\n",
			want:       []string{"registry.os.wiz.io/node:26.14.0-r0"},
		},
		{
			name:       "several ARGs on one line, quoted value, later ARG uses an earlier one",
			dockerfile: "ARG REG=\"registry.os.wiz.io\" VERSION='26.14.0'\nARG TAG=${VERSION}-r0\nFROM ${REG}/node:${TAG}\n",
			want:       []string{"registry.os.wiz.io/node:26.14.0-r0"},
		},
		{
			name: "default and alternative forms",
			dockerfile: "ARG SET=a\nARG EMPTY=\n" +
				"FROM x/${UNSET:-one}:${SET:-two}\n" +
				"FROM x/${UNSET-one}:${EMPTY-two}.\n" +
				"FROM x/${EMPTY:-one}:${SET:+yes}${UNSET:+no}\n" +
				"FROM x/${SET+yes}:${UNSET+no}z\n",
			want: []string{"x/one:a", "x/one:.", "x/one:yes", "x/yes:z"},
		},
		{
			name:       "ARG without a default cannot be expanded",
			dockerfile: "ARG VERSION\nFROM registry.os.wiz.io/node:${VERSION}\n",
			want:       []string{"registry.os.wiz.io/node:${VERSION}"},
			wantErrors: []bool{true},
		},
		{
			name:       "ARG declared after the first FROM does not apply to later FROMs",
			dockerfile: "FROM alpine AS one\nARG LATE=3\nFROM node:${LATE} AS two\n",
			want:       []string{"alpine", "node:${LATE}"},
			wantErrors: []bool{false, true},
		},
		{
			name: "scratch, earlier stages, flags, comments and case are handled",
			dockerfile: "# FROM commented/out:1\n" +
				"from --platform=$BUILDPLATFORM golang:1.23 as build\n" +
				"FROM scratch\n" +
				"FROM build AS test\n" +
				"FROM test\n" +
				"  FROM  node:20  # trailing comment\n",
			want: []string{"golang:1.23", "node:20"},
		},
		{
			name:       "ARG that is scratch",
			dockerfile: "ARG BASE=scratch\nFROM $BASE\n",
			want:       nil,
		},
		{
			name:       "lone dollar and escaped text are left alone",
			dockerfile: "FROM host:5000/a$/b\n",
			want:       []string{"host:5000/a$/b"},
		},
		{
			name:       "no Dockerfile content",
			dockerfile: "",
			want:       nil,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			images := parseFromImages(strings.NewReader(test.dockerfile))

			var got []string
			for _, image := range images {
				got = append(got, image.Ref)
			}
			if !reflect.DeepEqual(got, test.want) {
				t.Fatalf("refs: got %q, want %q", got, test.want)
			}
			for i, image := range images {
				wantError := test.wantErrors != nil && test.wantErrors[i]
				if (image.Err != nil) != wantError {
					t.Errorf("image %d (%s): error %v, want error: %v", i, image.Ref, image.Err, wantError)
				}
			}
		})
	}
}

func TestExpandVariablesErrors(t *testing.T) {
	vars := map[string]string{"A": "a"}
	for _, input := range []string{"${A", "${}", "${1A}", "${A:?msg}", "${A#a}", "$MISSING", "${MISSING}"} {
		if got, err := expandVariables(input, vars); err == nil {
			t.Errorf("expandVariables(%q) = %q, want an error", input, got)
		}
	}
}

func TestRegistryCredentialsLegacyFindsTheRegistryOfAReferenceItCannotParse(t *testing.T) {
	tests := []struct {
		image        string
		wantRegistry string
		wantUser     string
	}{
		// What went wrong: one slash and an unparseable tag was taken to be Docker Hub.
		{"registry.os.wiz.io/node:${NODE_VERSION}-r0", "registry.os.wiz.io", "wiz-user"},
		{"registry.os.wiz.io/node:26.14.0-r0", "registry.os.wiz.io", "wiz-user"},
		{"localhost/app:1", "localhost", ""},
		{"registry.example.com:5000/app", "registry.example.com:5000", ""},
		// Unchanged: Docker Hub images, and the earlier rule for references with more than one slash.
		{"node:${NODE_VERSION}-slim", "index.docker.io", "hub-user"},
		{"library/node:20", "index.docker.io", "hub-user"},
		{"someorg/node:20", "index.docker.io", "hub-user"},
		{"first/second/third", "first", ""},
	}

	t.Setenv("CDFLOW2_DOCKER_AUTH_REGISTRY_OS_WIZ_IO_USERNAME", "wiz-user")
	t.Setenv("CDFLOW2_DOCKER_AUTH_REGISTRY_OS_WIZ_IO_PASSWORD", "wiz-pass")
	t.Setenv("CDFLOW2_DOCKER_AUTH_INDEX_DOCKER_IO_USERNAME", "hub-user")
	t.Setenv("CDFLOW2_DOCKER_AUTH_INDEX_DOCKER_IO_PASSWORD", "hub-pass")

	for _, test := range tests {
		t.Run(test.image, func(t *testing.T) {
			user, _, registry := getRegistryCredentialsLegacy(test.image)
			if registry != test.wantRegistry || user != test.wantUser {
				t.Errorf("got registry %q user %q, want registry %q user %q", registry, user, test.wantRegistry, test.wantUser)
			}
		})
	}
}
