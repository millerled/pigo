package weixin

import (
	"context"
	"crypto/aes"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/millerled/pigo/internal/config"
)

func TestILinkClientAndAES(t *testing.T) {
	var gotAuth, gotUIN, gotCtxTok string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotUIN = r.Header.Get("X-WECHAT-UIN")
		switch r.URL.Path {
		case "/ilink/bot/getupdates":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ret":             0,
				"get_updates_buf": "buf2",
				"msgs":            []any{},
			})
		case "/ilink/bot/sendmessage":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if msg, ok := body["msg"].(map[string]any); ok {
				gotCtxTok, _ = msg["context_token"].(string)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"ret": 0, "errcode": 0})
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()

	cli := NewClient(srv.URL, srv.URL, "tok123", "direct")
	ctx := context.Background()
	resp, err := cli.GetUpdates(ctx, "buf1", 5*time.Second)
	if err != nil {
		t.Fatalf("GetUpdates: %v", err)
	}
	if resp["get_updates_buf"] != "buf2" || gotAuth != "Bearer tok123" || gotUIN == "" {
		t.Fatalf("unexpected headers/resp: auth=%q uin=%q resp=%v", gotAuth, gotUIN, resp)
	}

	if _, err := cli.SendText(ctx, "user1", "hello", "ctx_abc", "cid1"); err != nil {
		t.Fatalf("SendText: %v", err)
	}
	if gotCtxTok != "ctx_abc" {
		t.Fatalf("expected context_token ctx_abc, got %q", gotCtxTok)
	}

	// Test AES-128-ECB decrypt with PKCS7 padding
	key := []byte("0123456789abcdef")
	plain := []byte("hello wechat media!")
	pad := 16 - (len(plain) % 16)
	padded := append(append([]byte{}, plain...), make([]byte, pad)...)
	for i := len(plain); i < len(padded); i++ {
		padded[i] = byte(pad)
	}
	block, _ := aes.NewCipher(key)
	ct := make([]byte, len(padded))
	for i := 0; i < len(padded); i += 16 {
		block.Encrypt(ct[i:i+16], padded[i:i+16])
	}
	dec, err := DecryptAES128ECB(ct, key)
	if err != nil || string(dec) != string(plain) {
		t.Fatalf("DecryptAES128ECB failed: err=%v got=%q", err, string(dec))
	}

	b64Key := base64.StdEncoding.EncodeToString(key)
	parsedKey, err := ParseAESKey(b64Key)
	if err != nil || string(parsedKey) != string(key) {
		t.Fatalf("ParseAESKey failed: %v", err)
	}

	// Test chunking
	long := strings.Repeat("line of text\n", 200)
	chunks := SplitMarkdownChunks(long, 1800)
	if len(chunks) < 2 {
		t.Fatalf("expected multiple chunks, got %d", len(chunks))
	}

	// Test EncryptAES128ECB round-trip
	enc, err := EncryptAES128ECB(plain, key)
	if err != nil {
		t.Fatalf("EncryptAES128ECB: %v", err)
	}
	round, err := DecryptAES128ECB(enc, key)
	if err != nil || string(round) != string(plain) {
		t.Fatalf("AES round-trip mismatch: %q", string(round))
	}
}

func TestSendMediaFileMock(t *testing.T) {
	var sentAESKeyB64 string
	var gotCipherLen int
	var srvURL string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ilink/bot/getuploadurl":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ret":             0,
				"upload_full_url": srvURL + "/cdn/upload",
			})
		case "/cdn/upload":
			b, _ := io.ReadAll(r.Body)
			gotCipherLen = len(b)
			w.Header().Set("x-encrypted-param", "enc_param_ok")
			w.WriteHeader(200)
		case "/ilink/bot/sendmessage":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			msg := body["msg"].(map[string]any)
			items := msg["item_list"].([]any)
			img := items[0].(map[string]any)["image_item"].(map[string]any)
			media := img["media"].(map[string]any)
			sentAESKeyB64, _ = media["aes_key"].(string)
			_ = json.NewEncoder(w).Encode(map[string]any{"ret": 0, "errcode": 0})
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	tmp := filepath.Join(t.TempDir(), "pic.png")
	_ = os.WriteFile(tmp, []byte("fake-png-bytes-12345"), 0o644)

	cli := NewClient(srv.URL, srv.URL, "tok", "direct")
	if err := cli.SendMediaFile(context.Background(), "u1", tmp, "", "ctx1"); err != nil {
		t.Fatalf("SendMediaFile: %v", err)
	}
	if gotCipherLen == 0 || gotCipherLen%16 != 0 {
		t.Fatalf("expected padded ciphertext, got len=%d", gotCipherLen)
	}
	// Verify iLink base64(hex(16-byte key)) => 32 ASCII hex chars
	decoded, err := base64.StdEncoding.DecodeString(sentAESKeyB64)
	if err != nil || len(decoded) != 32 {
		t.Fatalf("expected base64(32-char hex), got %q", sentAESKeyB64)
	}
	if _, err := hex.DecodeString(string(decoded)); err != nil {
		t.Fatalf("decoded aes_key is not hex: %v", err)
	}
}

func TestBurstCoalescingAndStopBypass(t *testing.T) {
	ch := make(chan string, 4)
	ad := NewAdapter(config.WeixinConfig{}, t.TempDir(), nil)
	ad.SetBurstDelay(45 * time.Millisecond)
	ad.onDispatch = func(ctx context.Context, senderID, text, mediaNote, ctxTok string) {
		ch <- text
	}

	// Two rapid messages should coalesce into one combined message
	ad.enqueueBurst(context.Background(), "u1", "vps那个啊", "", nil, "ctx1")
	time.Sleep(15 * time.Millisecond)
	ad.enqueueBurst(context.Background(), "u1", "顺手", "", nil, "ctx2")

	select {
	case got := <-ch:
		if got != "vps那个啊\n顺手" {
			t.Fatalf("expected coalesced burst, got %q", got)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatalf("timed out waiting for coalesced burst")
	}

	// Stop word bypasses debounce and drops pending normal text
	ad.enqueueBurst(context.Background(), "u1", "排队中的旧消息", "", nil, "ctx3")
	ad.dropBurst("u1")
	ad.dispatchInbound(context.Background(), "u1", "停", "", nil, "ctx4")
	select {
	case got := <-ch:
		if got != "停" {
			t.Fatalf("expected immediate stop, got %q", got)
		}
	case <-time.After(200 * time.Millisecond):
		t.Fatalf("timed out waiting for stop")
	}
	time.Sleep(80 * time.Millisecond)
	select {
	case extra := <-ch:
		t.Fatalf("pending burst should have been dropped on stop, got %q", extra)
	default:
	}
}

func TestRepeatedCommandsWithDistinctMessageIDsNotSwallowed(t *testing.T) {
	ch := make(chan string, 4)
	ad := NewAdapter(config.WeixinConfig{
		AllowFrom: []string{"u1"},
		DMPolicy:  "allowlist",
	}, t.TempDir(), nil)
	ad.onDispatch = func(ctx context.Context, senderID, text, mediaNote, ctxTok string) {
		ch <- text
	}

	makeMsg := func(id, text string) map[string]any {
		return map[string]any{
			"message_id":   id,
			"from_user_id": "u1",
			"item_list": []any{
				map[string]any{"type": ItemText, "text_item": map[string]any{"text": text}},
			},
		}
	}

	ad.handleInbound(context.Background(), makeMsg("m1", "stop"))
	ad.handleInbound(context.Background(), makeMsg("m2", "stop"))
	// Duplicate delivery of m2 must be ignored.
	ad.handleInbound(context.Background(), makeMsg("m2", "stop"))

	for i := 0; i < 2; i++ {
		select {
		case got := <-ch:
			if got != "stop" {
				t.Fatalf("expected stop, got %q", got)
			}
		case <-time.After(300 * time.Millisecond):
			t.Fatalf("expected stop #%d to be dispatched", i+1)
		}
	}
	time.Sleep(50 * time.Millisecond)
	select {
	case extra := <-ch:
		t.Fatalf("duplicate message_id m2 should have been skipped, got %q", extra)
	default:
	}

	// Fail-closed allowlist check when policy is not "open" and allow_from is empty.
	closedAd := NewAdapter(config.WeixinConfig{DMPolicy: "allowlist"}, t.TempDir(), nil)
	if closedAd.isAllowed("stranger") {
		t.Fatalf("expected empty allowlist with allowlist policy to reject sender")
	}
}
