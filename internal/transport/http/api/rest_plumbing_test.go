package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"
)

func responseAllowlist() map[string]map[string]bool {
	result := make(map[string]map[string]bool, len(PublicResponseTypes))
	for _, typ := range PublicResponseTypes {
		fields := make(map[string]bool, typ.NumField())
		for index := 0; index < typ.NumField(); index++ {
			fields[strings.Split(typ.Field(index).Tag.Get("json"), ",")[0]] = true
		}
		result[typ.Name()] = fields
	}
	return result
}

func TestEveryPublicResponseHasAnExplicitAllowlistProjection(t *testing.T) {
	if err := ValidateResponseAllowlist(responseAllowlist()); err != nil {
		t.Fatal(err)
	}
	unknown := responseAllowlist()
	unknown["IssueResponse"]["password_hash"] = true
	if err := ValidateResponseAllowlist(unknown); err == nil {
		t.Fatal("an allowlist entry for an unknown field was accepted")
	}
	type embeddedResponse struct {
		UserResponse
	}
	if err := ValidatePublicResponseType(reflect.TypeOf(embeddedResponse{}), map[string]bool{"UserResponse": true}); err == nil {
		t.Fatal("an embedded response type was accepted")
	}
}

func TestResponseJSONIsStableAndDistinguishesNullFromOmitted(t *testing.T) {
	closed := APITimestamp(time.Date(2026, 12, 29, 10, 11, 12, 0, time.FixedZone("PST", -8*60*60)))
	response := IssueResponse{
		Number: 7, Title: "hello", Body: "world", State: "open",
		CreatedAt: NewAPITimestamp(time.Date(2026, 12, 29, 10, 11, 12, 0, time.UTC)),
		UpdatedAt: NewAPITimestamp(time.Date(2026, 12, 29, 10, 11, 13, 123000000, time.UTC)),
		ClosedAt:  &closed,
	}
	body, err := EncodeJSON(response)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"number":7,"title":"hello","body":"world","state":"open","user":null,"created_at":"2026-12-29T10:11:12Z","updated_at":"2026-12-29T10:11:13.123Z","closed_at":"2026-12-29T18:11:12Z"}` + "\n"
	if string(body) != want {
		t.Fatalf("JSON = %q, want %q", body, want)
	}
	var decoded map[string]any
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded["user"] != nil {
		t.Fatal("a nil response pointer was not explicit null")
	}
	if _, ok := decoded["description"]; ok {
		t.Fatal("an omitted optional field was emitted")
	}
}

func TestTimestampRoundTripsUnderANonUTCLocalZone(t *testing.T) {
	old := time.Local
	time.Local = time.FixedZone("Tokyo", 9*60*60)
	defer func() { time.Local = old }()
	original := NewAPITimestamp(time.Date(2026, 12, 29, 1, 2, 3, 456789000, time.FixedZone("source", -5*60*60)))
	body, err := EncodeJSON(struct {
		At APITimestamp `json:"at"`
	}{At: original})
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		At APITimestamp `json:"at"`
	}
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatal(err)
	}
	if !decoded.At.Time().Equal(original.Time()) || decoded.At.Time().Location() != time.UTC {
		t.Fatalf("round trip = %v (%v), want %v in UTC", decoded.At.Time(), decoded.At.Time().Location(), original.Time())
	}
}

func TestPaginationLinksAndClamp(t *testing.T) {
	base, _ := url.Parse("https://gitnest.example/api/v1/repos/a/r/issues?state=open")
	for _, test := range []struct {
		name  string
		page  int
		per   int
		total int
		want  []string
	}{
		{name: "first", page: 1, per: 2, total: 5, want: []string{`rel="next"`, `rel="last"`}},
		{name: "middle", page: 2, per: 2, total: 5, want: []string{`rel="first"`, `rel="prev"`, `rel="next"`, `rel="last"`}},
		{name: "last", page: 3, per: 2, total: 5, want: []string{`rel="first"`, `rel="prev"`}},
	} {
		t.Run(test.name, func(t *testing.T) {
			link := PaginationLinks(base, PageOptions{Page: test.page, PerPage: test.per}, test.total)
			for _, relation := range test.want {
				if !strings.Contains(link, relation) {
					t.Errorf("Link = %q, missing %s", link, relation)
				}
			}
		})
	}
	options, err := ParsePageOptions(url.Values{"per_page": {"1000"}})
	if err != nil || options.PerPage != 100 {
		t.Fatalf("clamp = %+v, %v", options, err)
	}
	page := Paginate([]int{1, 2, 3}, PageOptions{Page: 9, PerPage: 2})
	if len(page.Items) != 0 || page.Total != 3 {
		t.Fatalf("out-of-range = %+v, want empty page with total 3", page)
	}
}

func TestOpaqueCursorRoundTrip(t *testing.T) {
	cursor := EncodeCursor(130)
	if strings.Contains(cursor, "130") {
		t.Fatal("cursor exposed its offset")
	}
	offset, err := DecodeCursor(cursor)
	if err != nil || offset != 130 {
		t.Fatalf("cursor = %q, offset = %d, err = %v", cursor, offset, err)
	}
}

func TestConditionalJSONReturnsByteEmpty304(t *testing.T) {
	updated := time.Date(2026, 12, 29, 10, 11, 12, 0, time.UTC)
	first := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/api/v1/issues/1", nil)
	if err := WriteConditionalJSON(first, request, http.StatusOK, updated, map[string]string{"name": "one"}); err != nil {
		t.Fatal(err)
	}
	second := httptest.NewRecorder()
	request = httptest.NewRequest(http.MethodGet, "/api/v1/issues/1", nil)
	request.Header.Set("If-None-Match", first.Header().Get("ETag"))
	if err := WriteConditionalJSON(second, request, http.StatusOK, updated, map[string]string{"name": "one"}); err != nil {
		t.Fatal(err)
	}
	if second.Code != http.StatusNotModified || second.Body.Len() != 0 {
		t.Fatalf("conditional response = %d %q, want byte-empty 304", second.Code, second.Body.String())
	}
}

func TestIfMatchRejectsStaleMutation(t *testing.T) {
	if err := CheckIfMatch(`"stale"`, `"current"`); err != ErrPreconditionFailed {
		t.Fatalf("error = %v, want ErrPreconditionFailed", err)
	}
}

func TestReflectionRegistryContainsOnlyResponseStructs(t *testing.T) {
	for _, typ := range PublicResponseTypes {
		if typ.Kind() != reflect.Struct {
			t.Errorf("%s is %s, want struct", typ.Name(), typ.Kind())
		}
	}
}
