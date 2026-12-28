//go:build !windows

package oparchive

import "io/fs"

func sourceVolumeFlags(string) (uint32, error)                                      { return 0, nil }
func sourceInfoForVolume(_ uint32, _ string, info fs.FileInfo) (fs.FileInfo, error) { return info, nil }
