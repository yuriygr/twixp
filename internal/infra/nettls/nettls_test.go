package nettls

import (
	"net/http"
	"testing"
)

func TestRootCAsParsed(t *testing.T) {
	if n := len(RootCAs().Subjects()); n < 100 {
		t.Fatalf("встроенных корней %d — бандл разобран не целиком?", n)
	}
}

func TestHTTPTransportSettings(t *testing.T) {
	tr := HTTPTransport()
	if tr.Proxy == nil {
		t.Fatal("транспорт должен брать прокси из окружения")
	}
	if tr.IdleConnTimeout <= 0 {
		t.Fatal("простаивающие соединения должны закрываться")
	}
	if tr.TLSClientConfig == nil || tr.TLSClientConfig.RootCAs != RootCAs() {
		t.Fatal("транспорт должен использовать встроенные корни")
	}
}

func TestHTTPTransportUsesEnvProxy(t *testing.T) {
	// ProxyFromEnvironment читает окружение один раз за процесс, поэтому
	// проверяем саму функцию, а не результат на произвольном окружении.
	tr := HTTPTransport()
	req, _ := http.NewRequest("GET", "https://api.twitch.tv/helix", nil)
	got, err := tr.Proxy(req)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := http.ProxyFromEnvironment(req)
	if (got == nil) != (want == nil) || (got != nil && got.String() != want.String()) {
		t.Fatalf("прокси %v, ожидали %v", got, want)
	}
}
