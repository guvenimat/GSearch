package search

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestTurkishStemming(t *testing.T) {
	t.Parallel()
	for _, group := range []string{
		"telefon telefonlar telefonu telefonun telefona telefonda telefondan telefonum telefonumuz telefonunuz telefonunu telefonunda telefonları telefonlarını telefonlarımızdan telefonla telefondaki",
		"kitap kitaplar kitabı kitabın kitapta kitaptan kitabım kitabımız kitabında kitabını kitapları kitaplarımızda",
		"çocuk çocuklar çocuğu çocuğun çocuğa çocukta çocuktan çocukları çocuklarımız",
		"araba arabalar arabayı arabaya arabada arabadan arabası arabasını arabasının arabasında arabamız arabayla arabasıyla",
		"ayakkabı ayakkabılar ayakkabısı ayakkabıyı ayakkabıya ayakkabım ayakkabının ayakkabıları ayakkabılarını",
		"ağaç ağaçlar ağacı ağacın ağaca ağaçta ağaçtan",
		"domates domatesler domatesi domatesin",
		"kadın kadınlar kadını kadının kadına kadınların",
		"adres adresler adresi adresini adresinde adrese",
		"olay olaylar olayı olayın olaya olaylarda",
		"makine makineler makineyi makineye makinesi makineleri",
		"ev evler evleri evlerin evlerde evlerimizden",
		"saat saatler saati saatin saatleri",
	} {
		words := strings.Fields(group)
		want := stemTurkish(words[0])
		for _, word := range words {
			if got := stemTurkish(word); got != want {
				t.Errorf("stem of %q = %q, want %q", word, got, want)
			}
		}
	}
	for _, pair := range []string{
		"kar kara", "alt altın", "ne neden", "araba arap", "yak yakın", "ad at", "hasta has", "pasta pas", "kol kola", "elma elmas", "masa mas",
	} {
		words := strings.Fields(pair)
		if a, b := stemTurkish(words[0]), stemTurkish(words[1]); a == b {
			t.Errorf("%q and %q share the stem %q", words[0], words[1], a)
		}
	}
	if got := stemTurkish(""); got != "" {
		t.Errorf("stem of an empty word = %q", got)
	}
}

func TestTurkishAnalyzer(t *testing.T) {
	t.Parallel()
	for input, want := range map[string][]string{
		"IŞIK İNCE I\u0307nci ışık":        {"ışık", "ince", "inci", "ışık"},
		"Ankara'da Türkiye’nin 'tek' yolu": {"ankar", "türki", "tek", "yolu"},
		"İstanbul'dan, 2024'te":            {"istanbul", "2024"},
		"":                                 nil,
	} {
		var got []string
		for _, token := range (TurkishAnalyzer{}).Analyze(input) {
			got = append(got, token.Term)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("Analyze(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestAnalyzerPerField(t *testing.T) {
	t.Parallel()
	mapping := Mapping{"tr": {Type: Text, Analyzer: turkishAnalyzer}, "en": {Type: Text}}
	dir := t.TempDir()
	if err := createShard(dir, mapping); err != nil {
		t.Fatal(err)
	}
	ix, err := openTestShard(dir, defaultFlushBytes)
	if err != nil {
		t.Fatal(err)
	}
	put(t, ix, "1", `{"tr":"IŞIKLI ayakkabıları Ankara'da","en":"IŞIKLI kitapları"}`)
	put(t, ix, "2", `{"tr":"eski kitaplar"}`)
	check := func(stage string, ix *shard) {
		t.Helper()
		for query, want := range map[string][]string{
			`{"match":{"tr":"ışıklı ayakkabı"}}`:                       {"1"},
			`{"match":{"tr":"kitabı"}}`:                                {"2"},
			`{"match":{"en":"kitap"}}`:                                 {},
			`{"match":{"en":"ışıklı"}}`:                                {},
			`{"match_phrase":{"tr":"ayakkabı Ankara"}}`:                {"1"},
			`{"match_bool_prefix":{"tr":"eski kit"}}`:                  {"2"},
			`{"match":{"tr":{"query":"kitpalar","fuzziness":"auto"}}}`: {"2"},
		} {
			if got := hitIDs(searchFor(t, ix, query)); !slices.Equal(got, want) {
				t.Errorf("%s: %s: ids = %v, want %v", stage, query, got, want)
			}
		}
	}
	check("active", ix)
	q, _ := ParseQuery([]byte(`{"match":{"tr":"ayakkabı ankara"}}`))
	result, err := ix.Search(SearchRequest{Query: q, Size: 1, Highlight: &Highlight{Fields: []string{"tr"}, Pre: "[", Post: "]"}})
	if err != nil || result.Hits[0].Highlights["tr"] != "IŞIKLI [ayakkabıları] [Ankara]'da" {
		t.Errorf("result = %+v, err = %v", result, err)
	}
	put(t, ix, "2", `{"tr":"yeni kitaplar"}`)
	put(t, ix, "2", `{"tr":"eski kitaplar"}`)
	flush(t, ix)
	check("flushed", ix)
	check("reopened", reopen(t, crash(ix)))
}

func TestOldManifestIsUpgraded(t *testing.T) {
	t.Parallel()
	ix := catalog(t)
	path := filepath.Join(crash(ix), manifestFile)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatal(err)
	}
	raw["version"] = oldManifestVersion
	raw["mapping"] = map[string]string{"title": "text", "brand": "keyword", "price": "number"}
	if data, err = json.Marshal(raw); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	upgraded := reopen(t, ix.dir)
	if !reflect.DeepEqual(upgraded.mapping, testMapping) {
		t.Errorf("mapping = %v", upgraded.mapping)
	}
	flush(t, upgraded)
	m, err := readManifest(ix.dir)
	if err != nil || !reflect.DeepEqual(Mapping(m.Mapping), testMapping) {
		t.Errorf("manifest = %+v, err = %v", m, err)
	}
	if data, err = os.ReadFile(path); err != nil || !strings.Contains(string(data), `"version":2`) {
		t.Errorf("manifest was not upgraded: %s, err = %v", data, err)
	}
	if got := hitIDs(searchFor(t, upgraded, `{"match":{"title":"tent"}}`)); !slices.Equal(got, []string{"4"}) {
		t.Errorf("ids = %v", got)
	}
}

func TestInvalidAnalyzers(t *testing.T) {
	t.Parallel()
	for _, f := range []Field{{Type: Text, Analyzer: "klingon"}, {Type: Keyword, Analyzer: turkishAnalyzer}, {Type: Number, Analyzer: standardAnalyzer}} {
		if err := validateMapping(Mapping{"a": f}); !errors.Is(err, ErrInvalid) {
			t.Errorf("%+v: err = %v", f, err)
		}
	}
	if err := validateMapping(Mapping{"a": {Type: Text, Analyzer: standardAnalyzer}}); err != nil {
		t.Error(err)
	}
}

func TestAutoFuzzinessUsesTheTypedWord(t *testing.T) {
	t.Parallel()
	q := &MatchQuery{Fuzziness: autoFuzziness}
	for _, c := range []struct {
		term, word string
		want       int
	}{
		{"im", "im", 0}, {"shoes", "shoes", 1}, {"runing", "runing", 2},
		{"ramtu", "ramtular", 2}, {"ev", "evlerimizden", 0}, {"okul", "okullardan", 1},
	} {
		if got := q.edits(c.term, c.word); got != c.want {
			t.Errorf("edits(%q, %q) = %d, want %d", c.term, c.word, got, c.want)
		}
	}
	dir := t.TempDir()
	if err := createShard(dir, Mapping{"title": {Type: Text, Analyzer: turkishAnalyzer}}); err != nil {
		t.Fatal(err)
	}
	ix := reopen(t, dir)
	put(t, ix, "1", `{"title":"Taze armutlar"}`)
	parsed, err := ParseQuery([]byte(`{"match":{"title":{"query":"taze ramtular","operator":"and","fuzziness":"auto"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	result, err := ix.Search(SearchRequest{Query: parsed, Size: 1, Highlight: &Highlight{Fields: []string{"title"}, Pre: "[", Post: "]"}})
	if err != nil || len(result.Hits) != 1 || result.Hits[0].Highlights["title"] != "[Taze] [armutlar]" {
		t.Errorf("result = %+v, err = %v", result, err)
	}
}
