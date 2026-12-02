//go:build linux || darwin || freebsd

package main

/*
#cgo linux freebsd LDFLAGS: -ldl
#define _GNU_SOURCE
#include <dlfcn.h>
#include <stdlib.h>
#include <string.h>

static char* cliproxy_module_path_utf8(void) {
	Dl_info info;
	if (dladdr((void*)&cliproxy_module_path_utf8, &info) == 0 || info.dli_fname == NULL) {
		return NULL;
	}
	return strdup(info.dli_fname);
}
*/
import "C"

import (
	"errors"
	"path/filepath"
	"unsafe"
)

func currentModulePath() (string, error) {
	raw := C.cliproxy_module_path_utf8()
	if raw == nil {
		return "", errors.New("cannot resolve plugin module path with dladdr")
	}
	defer C.free(unsafe.Pointer(raw))
	return filepath.Abs(C.GoString(raw))
}
