# NOTES — gateway

## Durum (2026-10-18)
**Aşama 1 (çekirdek proxy) bitti.** Sıradaki: Aşama 2 (throttle entegrasyonu, circuit breaker, tema uyumlu hata sayfaları). Spec: `PROJECT.md`.

## Aşama 1 — ne var
- `internal/config`: JSON, katı decode, varsayılanlar, tüm hatalar `errors.Join` ile tek seferde. Dinleyici başına host sahipliği + tek catch-all kontrolü. `ValidHost` proxy ile ortak.
- `internal/proxy`: `New(cfg, log)`, `Listeners()`, `Handler(listen)`, `Drain()`, `Close()`. Route başına ayrı `http.Transport` (`ResponseHeaderTimeout` = route timeout, `MaxConnsPerHost`, `DisableCompression`). `httputil.ReverseProxy` + `Rewrite`.
  - Gövde: `MaxBytesReader` + `ResponseController.SetReadDeadline`. EOF'ta deadline kalkar. Hatada deadline `now` yapılır, çünkü net/http kırık gövdenin kalanını okumaya çalışıyor ve deadline yoksa sonsuza kadar asılıyordu (test bunu yakaladı).
  - Drain: SSE yanıtları `ModifyResponse`'ta kayda girer. `Drain()` context'leri iptal eder, ReverseProxy `ErrAbortHandler` ile bağlantıyı keser. Drain sonrası başlayan akış hemen kesilir.
  - `responseWriter` (status/bytes, `Unwrap`) Aşama 3'te access log için hazır. `fail()` düz metin. Aşama 2'de tema uyumlu hale gelecek.
  - Fuzz bulgusu: `Header.Del` yalnız kanonik anahtarı siliyor. İstemci IP başlıkları artık `EqualFold` ile siliniyor.
- `cmd/gateway`: `-config`, `-check`. Önce bütün adresler bind edilir, sonra servis başlar. Admin: `GET /healthz`. SIGTERM → Drain → Shutdown (timeout'ta Close).
- Testler: config tablosu (24 hatalı durum + toplu hata), proxy uçtan uca (güvenilmeyen/güvenilir peer başlıkları, hop-by-hop, Server sızıntısı, routing, 405/413 (bildirilen + chunked), 408 slowloris gövde, 502/504, request ID, SSE tamponsuz + Drain, graceful shutdown), recover, 2 fuzz. Race temiz (Docker, `-count=3`). Binary duman testi Docker'da yapıldı (200/502/404, bad config exit 2, SIGTERM exit 0).

## Kararlar (kullanıcı 2026-10-18'de onayladı, hepsi öneri yönünde)
1. **Yerel yönlendirme:** gateway birden fazla porttan dinler; route `listen` ve/veya `hosts` ile eşleşir. Host başlığı değişmez (relay/quorum/impact Origin==Host kontrolü yapıyor).
2. **Config:** JSON, `DisallowUnknownFields` ile katı; hatalı config ile servis başlamaz. Hot reload (SIGHUP) ilk sürümde yok (container restart + graceful shutdown).
3. **IP gizliliği:** access log'da günlük değişen, yalnız bellekte duran tuzla HMAC'in kısa hali. Gerçek IP hiçbir yere yazılmaz.
4. **Panel:** ayrı `gateway.easlkad.live`, yerelde `:8087`.
5. **Demo limitleri korunur** (savunma derinliği). Demolar gateway'i güvenilir proxy olarak tanır, `X-Real-IP`'yi ondan alır.
- WebSocket yok: hiçbir demo kullanmıyor (kontrol edildi). `Upgrade` başlığı upstream'e iletilmez.
- throttle'a `throttlehttp.ClientAddr` eklendi (throttle commit `16e14ad`): gateway upstream'e tam adresi iletir, `ClientIP` anahtarı (/64) aynı güven kurallarıyla çözülür.
- Race: Windows gcc 64-bit değil → WSL Docker `golang:1.27.2` içinde.
