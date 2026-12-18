package simplestreams

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProductsToLXDValidatesFingerprint(t *testing.T) {
	validFP := strings.Repeat("a", 64)

	tests := []struct {
		name        string
		fingerprint string
		wantImages  int
	}{
		{
			name:        "valid 64-character lowercase hex fingerprint",
			fingerprint: validFP,
			wantImages:  1,
		},
		{
			name:        "path traversal fingerprint",
			fingerprint: "../sentinel",
			wantImages:  0,
		},
		{
			name:        "short hex fingerprint",
			fingerprint: "deadbeef",
			wantImages:  0,
		},
		{
			name:        "uppercase hex fingerprint",
			fingerprint: strings.Repeat("A", 64),
			wantImages:  0,
		},
		{
			name:        "non-hex 64-character fingerprint",
			fingerprint: strings.Repeat("g", 64),
			wantImages:  0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			products := Products{
				Format:    "products:1.0",
				ContentID: "images",
				DataType:  "image-downloads",
				Products: map[string]Product{
					"test:amd64:default": {
						Aliases:         "test",
						Architecture:    "x86_64",
						OperatingSystem: "Test",
						Release:         "1",
						ReleaseTitle:    "1",
						Versions: map[string]ProductVersion{
							"20261108": {
								Items: map[string]ProductVersionItem{
									"meta": {
										FileType:   "lxd_combined.tar.gz",
										Path:       "images/test.tar.gz",
										HashSha256: tt.fingerprint,
										Size:       4,
									},
								},
							},
						},
					},
				},
			}

			images, downloads := products.ToLXD()
			require.Len(t, images, tt.wantImages)
			assert.Len(t, downloads, tt.wantImages)
		})
	}
}

func TestProductsToLXDSkipsDuplicateFileTypes(t *testing.T) {
	validFP := strings.Repeat("a", 64)

	item := func(fileType string, path string) ProductVersionItem {
		return ProductVersionItem{
			FileType:              fileType,
			Path:                  path,
			HashSha256:            validFP,
			LXDHashSha256SquashFs: validFP,
			Size:                  4,
		}
	}

	tests := []struct {
		name       string
		items      map[string]ProductVersionItem
		wantImages int
	}{
		{
			name: "one metadata and one root file",
			items: map[string]ProductVersionItem{
				"lxd.tar.xz": item("lxd.tar.xz", "images/lxd.tar.xz"),
				"squashfs":   item("squashfs", "images/rootfs.squashfs"),
			},
			wantImages: 1,
		},
		{
			name: "duplicate metadata and root files",
			items: map[string]ProductVersionItem{
				"lxd.tar.xz":   item("lxd.tar.xz", "images/lxd.tar.xz"),
				"lxd.tar.xz.2": item("lxd.tar.xz", "images/lxd2.tar.xz"),
				"squashfs":     item("squashfs", "images/rootfs.squashfs"),
				"squashfs.2":   item("squashfs", "images/rootfs2.squashfs"),
			},
			wantImages: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			products := Products{
				Products: map[string]Product{
					"test:amd64:default": {
						Aliases:         "test,test/1",
						Architecture:    "x86_64",
						OperatingSystem: "Test",
						Release:         "1",
						ReleaseTitle:    "1",
						Versions: map[string]ProductVersion{
							"20261108": {Items: tt.items},
						},
					},
				},
			}

			images, _ := products.ToLXD()
			require.Len(t, images, tt.wantImages)
		})
	}
}
