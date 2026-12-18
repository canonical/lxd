package shared

import (
	"reflect"
	"testing"
)

func TestCleanTarEnv(t *testing.T) {
	input := []string{
		"PATH=/usr/bin:/bin",
		"TAR_OPTIONS=--verbose",
		"TAPE=remote:/dev/st0",
		"SIMPLE_BACKUP_SUFFIX=.bak",
		"VERSION_CONTROL=numbered",
		"POSIXLY_CORRECT=1",
		"LD_LIBRARY_PATH=/snap/lxd/current/lib",
		"TAR_EXTRA=keep",
	}

	got := CleanTarEnv(input)
	want := []string{
		"PATH=/usr/bin:/bin",
		"LD_LIBRARY_PATH=/snap/lxd/current/lib",
		"TAR_EXTRA=keep",
	}

	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Expected %v, got %v", want, got)
	}
}
