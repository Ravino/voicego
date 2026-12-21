//go:build linux && newfon && cgo

package main

/*
#define _GNU_SOURCE
#include <locale.h>
#include <stdlib.h>
#include <lexdb.h>

static inline RULEXDB *newfon_open_rulex(const char *path, locale_t locale) {
	locale_t previous = uselocale(locale);
	RULEXDB *db = rulexdb_open(path, RULEXDB_SEARCH);
	uselocale(previous);
	return db;
}

static inline int newfon_search_rulex(RULEXDB *db, const char *key, char *out, locale_t locale) {
	locale_t previous = uselocale(locale);
	int rc = rulexdb_search(db, key, out, 0);
	uselocale(previous);
	return rc;
}
*/
import "C"

import (
	"context"
	"errors"
	"fmt"
	"unsafe"

	"golang.org/x/text/encoding/charmap"
	enginesdk "voicego/pkg/sdk/engine"
)

type rulexDictionary struct {
	exec   *enginesdk.CGoExecutor
	db     *C.RULEXDB
	locale C.locale_t
}

func openRulex(path string) (*rulexDictionary, error) {
	dict := &rulexDictionary{exec: enginesdk.NewCGoExecutor()}
	if err := dict.exec.Start(); err != nil {
		return nil, err
	}
	// The native LMDB read transaction is opened, read and closed on this thread.
	err := dict.exec.Submit(context.Background(), func() error {
		name := C.CString("ru_RU.KOI8-R")
		defer C.free(unsafe.Pointer(name))
		locale := C.newlocale(C.LC_CTYPE_MASK|C.LC_COLLATE_MASK, name, nil)
		if locale == nil {
			return errors.New("Rulex requires the ru_RU.KOI8-R locale")
		}
		filename := C.CString(path)
		defer C.free(unsafe.Pointer(filename))
		db := C.newfon_open_rulex(filename, locale)
		if db == nil {
			C.freelocale(locale)
			return fmt.Errorf("cannot open Rulex dictionary %q", path)
		}
		dict.db, dict.locale = db, locale
		return nil
	})
	if err != nil {
		_ = dict.exec.Stop()
		return nil, err
	}
	return dict, nil
}

func (d *rulexDictionary) search(ctx context.Context, word string) (string, error) {
	key, err := charmap.KOI8R.NewEncoder().String(word)
	if err != nil || len(key) > C.RULEXDB_MAX_KEY_SIZE {
		return word, nil
	}
	value, err := d.exec.SubmitValue(ctx, func() (any, error) {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if d.db == nil {
			return "", errors.New("Rulex dictionary is closed")
		}
		input := C.CString(key)
		defer C.free(unsafe.Pointer(input))
		var result [C.RULEXDB_BUFSIZE]C.char
		if C.newfon_search_rulex(d.db, input, &result[0], d.locale) != C.RULEXDB_SUCCESS {
			return word, nil
		}
		return charmap.KOI8R.NewDecoder().String(C.GoString(&result[0]))
	})
	if err != nil {
		return "", err
	}
	return value.(string), nil
}

func (d *rulexDictionary) close() error {
	err := d.exec.Submit(context.Background(), func() error {
		C.rulexdb_close(d.db)
		C.freelocale(d.locale)
		d.db, d.locale = nil, nil
		return nil
	})
	return errors.Join(err, d.exec.Stop())
}
