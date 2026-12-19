package main

import "testing"

// TestCatalog_CanonicalTagLookup pins that RHVoice's catalog stores canonical
// language tags and resolves canonical/lower-case/region-tagged wire queries.
func TestCatalog_CanonicalTagLookup(t *testing.T) {
	infos := []voiceInfo{
		{Name: "Irina", Language: "ru", Country: "RU"},
		{Name: "Aleksandr", Language: "ru", Country: "RU"},
		{Name: "BDL", Language: "en", Country: "US"},
		{Name: "Cartina", Language: "es-419", Country: "419"},
	}
	c := newCatalog(infos, 24000)
	if !c.hasLanguage("ru") || !c.hasLanguage("ru-RU") || !c.hasLanguage("RU") {
		t.Error("catalog does not accept ru/ru-RU/RU")
	}
	if !c.hasLanguage("es-419") {
		t.Error("catalog does not accept es-419")
	}
	if c.hasLanguage("es-MX") {
		t.Error("es-419 catalog must not match es-MX")
	}
	if vs := c.listVoices("ru-RU"); len(vs) != 2 {
		t.Errorf("listVoices(ru-RU) = %d voices, want 2", len(vs))
	}
	if vs := c.listVoices("es-419"); len(vs) != 1 || vs[0].GetName() != "Cartina" {
		t.Errorf("listVoices(es-419) = %v, want Cartina", vs)
	}
}
