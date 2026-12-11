package service

import (
	"strconv"
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// Codex clients may attach a configured approximate user_location to hosted
// web_search tools (tools[].user_location in Responses/WS payloads) and
// standalone search settings (settings.user_location in /alpha/search).
// When exit-IP timezone alignment is active, we rewrite a client-provided
// non-null user_location to match the account's resolved exit geo+timezone, or
// delete user_location cleanly if consistent exit geo is unavailable. We never
// fabricate user_location when the client omitted it or sent null.
const (
	codexWireLocationCityExtraKey    = "codex_wire_location_city"
	codexWireLocationRegionExtraKey  = "codex_wire_location_region"
	codexWireLocationCountryExtraKey = "codex_wire_location_country"
)

const (
	codexWebSearchToolPrefix        = "web_search"
	codexUserLocationDeleteAttempts = 8
)

// codexWireLocation returns the resolved exit city/region/country tuple when
// all three are present, the account is not opted out, timezone is not manually
// overridden to a valid IANA name, and the resolved proxy tag matches the
// account's current proxy.
func codexWireLocation(account *Account) (city, region, country string, ok bool) {
	return codexWireLocationForProxyTag(account, codexWireTimezoneProxyTag(account))
}

// codexWireLocationForRoute returns the resolved exit city/region/country tuple
// for the active proxy route. On failover, it reads strictly from the in-memory
// per-proxy geo cache so stale primary location is never leaked over a backup IP.
func codexWireLocationForRoute(account *Account, route openAIProxyRoute) (city, region, country string, ok bool) {
	if !codexWireTimezoneEnabled(account) {
		return "", "", "", false
	}
	if name := strings.TrimSpace(account.GetExtraString(codexWireTimezoneExtraKey)); name != "" {
		if _, err := codexWireTimezoneLocation(name); err == nil {
			return "", "", "", false
		}
	}
	if !route.IsFailover {
		return codexWireLocation(account)
	}
	exit, found := getCodexWireProxyGeoCache(codexWireRouteProxyTag(route))
	if !found {
		return "", "", "", false
	}
	city = strings.TrimSpace(exit.city)
	region = strings.TrimSpace(exit.region)
	country = strings.TrimSpace(exit.country)
	if city == "" || region == "" || country == "" {
		return "", "", "", false
	}
	return city, region, country, true
}

func codexWireLocationForProxyTag(account *Account, proxyTag string) (city, region, country string, ok bool) {
	if !codexWireTimezoneEnabled(account) {
		return "", "", "", false
	}
	if name := strings.TrimSpace(account.GetExtraString(codexWireTimezoneExtraKey)); name != "" {
		// Mirror codexWireTimezoneName: only a valid manual override suppresses
		// auto-resolved exit geo.
		if _, err := codexWireTimezoneLocation(name); err == nil {
			return "", "", "", false
		}
	}
	if proxyTag == "" || account.GetExtraString(codexWireTimezoneResolvedProxyExtraKey) != proxyTag {
		return "", "", "", false
	}
	city = strings.TrimSpace(account.GetExtraString(codexWireLocationCityExtraKey))
	region = strings.TrimSpace(account.GetExtraString(codexWireLocationRegionExtraKey))
	country = strings.TrimSpace(account.GetExtraString(codexWireLocationCountryExtraKey))
	if city == "" || region == "" || country == "" {
		return "", "", "", false
	}
	return city, region, country, true
}

// rewriteCodexWebSearchUserLocation aligns tools[].user_location in Responses
// and WebSocket payloads when exit-IP timezone alignment is active.
func rewriteCodexWebSearchUserLocation(account *Account, body []byte) []byte {
	if len(body) == 0 || !codexWireTimezoneEnabled(account) {
		return body
	}
	return rewriteCodexWebSearchUserLocationWith(account, codexWireTimezoneName(account), body)
}

// rewriteCodexWebSearchUserLocationForRoute aligns tools[].user_location using
// the active proxy route's exit timezone and geo metadata.
func rewriteCodexWebSearchUserLocationForRoute(account *Account, route openAIProxyRoute, body []byte) []byte {
	if len(body) == 0 || !codexWireTimezoneEnabled(account) {
		return body
	}
	city, region, country, haveGeo := codexWireLocationForRoute(account, route)
	return rewriteCodexWebSearchUserLocationWithGeo(codexWireTimezoneNameForRoute(account, route), city, region, country, haveGeo, body)
}

// rewriteCodexAlphaSearchUserLocation aligns settings.user_location in
// /alpha/search payloads when exit-IP timezone alignment is active.
func rewriteCodexAlphaSearchUserLocation(account *Account, body []byte) []byte {
	if len(body) == 0 || !codexWireTimezoneEnabled(account) {
		return body
	}
	timezone := strings.TrimSpace(codexWireTimezoneName(account))
	if timezone == "" || !gjson.ValidBytes(body) {
		return body
	}
	if !codexUserLocationPresent(gjson.GetBytes(body, "settings.user_location")) {
		return body
	}
	next, ok := rewriteCodexUserLocationAt(body, "settings.user_location", account, timezone)
	if !ok {
		return body
	}
	return next
}

// rewriteCodexWebSearchUserLocationWith rewrites or removes tools[].user_location
// for web_search tools when timezone is active and the client already sent a
// non-null user_location.
func rewriteCodexWebSearchUserLocationWith(account *Account, timezone string, body []byte) []byte {
	city, region, country, haveGeo := codexWireLocation(account)
	return rewriteCodexWebSearchUserLocationWithGeo(timezone, city, region, country, haveGeo, body)
}

func rewriteCodexWebSearchUserLocationWithGeo(timezone, city, region, country string, haveGeo bool, body []byte) []byte {
	timezone = strings.TrimSpace(timezone)
	if timezone == "" || len(body) == 0 || !gjson.ValidBytes(body) {
		return body
	}
	tools := gjson.GetBytes(body, "tools")
	if !tools.IsArray() {
		return body
	}
	indexes := make([]int, 0, 4)
	tools.ForEach(func(key, tool gjson.Result) bool {
		if codexToolCarriesWebSearchLocation(tool) {
			indexes = append(indexes, int(key.Int()))
		}
		return true
	})
	if len(indexes) == 0 {
		return body
	}
	next := body
	for _, index := range indexes {
		updated, ok := rewriteCodexUserLocationAtWithGeo(next, "tools."+strconv.Itoa(index)+".user_location", timezone, city, region, country, haveGeo)
		if !ok {
			return body
		}
		next = updated
	}
	return next
}

// rewriteCodexUserLocationAt deletes all duplicate occurrences of path and
// either replaces it with the exit approximate location or leaves it deleted
// when consistent exit geo is unavailable.
func rewriteCodexUserLocationAt(body []byte, path string, account *Account, timezone string) ([]byte, bool) {
	city, region, country, haveGeo := codexWireLocation(account)
	return rewriteCodexUserLocationAtWithGeo(body, path, timezone, city, region, country, haveGeo)
}

func rewriteCodexUserLocationAtWithGeo(body []byte, path, timezone, city, region, country string, haveGeo bool) ([]byte, bool) {
	for attempt := 0; gjson.GetBytes(body, path).Exists(); attempt++ {
		if attempt >= codexUserLocationDeleteAttempts {
			return nil, false
		}
		next, err := sjson.DeleteBytes(body, path)
		if err != nil {
			return nil, false
		}
		body = next
	}
	if !haveGeo {
		return body, true
	}
	raw := `{"type":"approximate","country":` + codexJSONString(country) +
		`,"region":` + codexJSONString(region) +
		`,"city":` + codexJSONString(city) +
		`,"timezone":` + codexJSONString(timezone) + `}`
	next, err := sjson.SetRawBytes(body, path, []byte(raw))
	if err != nil {
		return nil, false
	}
	return next, true
}

// codexToolCarriesWebSearchLocation reports whether a tool object is a
// web_search variant with a client-provided non-null user_location.
func codexToolCarriesWebSearchLocation(tool gjson.Result) bool {
	if !tool.IsObject() || !codexUserLocationPresent(tool.Get("user_location")) {
		return false
	}
	matched := false
	tool.ForEach(func(key, value gjson.Result) bool {
		if key.Str != "type" || value.Type != gjson.String {
			return true
		}
		if value.Str == codexWebSearchToolPrefix ||
			strings.HasPrefix(value.Str, codexWebSearchToolPrefix+"_") {
			matched = true
		}
		return true
	})
	return matched
}

// codexUserLocationPresent treats explicit JSON null as absent so we never
// fabricate a location for a client that did not send one.
func codexUserLocationPresent(value gjson.Result) bool {
	return value.Exists() && value.Type != gjson.Null
}

// codexJSONString encodes a JSON string literal without HTML escaping.
func codexJSONString(value string) string {
	raw, err := marshalOpenAIUpstreamJSON(value)
	if err != nil {
		return `""`
	}
	return string(raw)
}
