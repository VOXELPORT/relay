package main

import "testing"

func TestModDownloadsCountTheJarsNotTheSources(t *testing.T) {
	counted := []string{"VoxelPort-1.5.0.jar", "VoxelPort-Fabric.jar"}
	skipped := []string{"VoxelPort-1.5.0-sources.jar", "notes.txt", "latest.yml", "app.blockmap"}
	for _, n := range counted {
		if isModMetadata(n) {
			t.Errorf("%s should count as a download", n)
		}
	}
	for _, n := range skipped {
		if !isModMetadata(n) {
			t.Errorf("%s should not count as a download", n)
		}
	}
}

func TestAppDownloadsStillCountSourceNamedFiles(t *testing.T) {
	// Only the mod skips -sources.jar; the app's rule is unchanged.
	if isAppMetadata("VoxelPort-Setup.exe") || isAppMetadata("VoxelPort-Linux.tar.gz") {
		t.Fatal("installers must count")
	}
	if !isAppMetadata("latest.yml") || !isAppMetadata("SHA256SUMS.txt") || !isAppMetadata("x.blockmap") {
		t.Fatal("update metadata must not count")
	}
	if isAppMetadata("thing-sources.jar") {
		t.Fatal("the app rule must not change")
	}
}
