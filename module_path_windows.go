//go:build windows

package main

/*
#include <windows.h>
#include <stdlib.h>

static char* cliproxy_module_path_utf8(void) {
	HMODULE module = NULL;
	if (!GetModuleHandleExW(
		GET_MODULE_HANDLE_EX_FLAG_FROM_ADDRESS | GET_MODULE_HANDLE_EX_FLAG_UNCHANGED_REFCOUNT,
		(LPCWSTR)&cliproxy_module_path_utf8,
		&module)) {
		return NULL;
	}

	DWORD capacity = 512;
	for (;;) {
		wchar_t* wide = (wchar_t*)malloc(sizeof(wchar_t) * capacity);
		if (wide == NULL) {
			return NULL;
		}
		DWORD length = GetModuleFileNameW(module, wide, capacity);
		if (length == 0) {
			free(wide);
			return NULL;
		}
		if (length < capacity - 1) {
			int utf8_length = WideCharToMultiByte(CP_UTF8, 0, wide, (int)length, NULL, 0, NULL, NULL);
			if (utf8_length <= 0) {
				free(wide);
				return NULL;
			}
			char* utf8 = (char*)malloc((size_t)utf8_length + 1);
			if (utf8 == NULL) {
				free(wide);
				return NULL;
			}
			WideCharToMultiByte(CP_UTF8, 0, wide, (int)length, utf8, utf8_length, NULL, NULL);
			utf8[utf8_length] = '\0';
			free(wide);
			return utf8;
		}
		free(wide);
		if (capacity > 32768) {
			return NULL;
		}
		capacity *= 2;
	}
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
		return "", errors.New("cannot resolve plugin DLL path")
	}
	defer C.free(unsafe.Pointer(raw))
	return filepath.Abs(C.GoString(raw))
}
