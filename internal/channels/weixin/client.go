package weixin

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/md5"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/millerled/pigo/internal/llm"
	"github.com/mdp/qrterminal/v3"
)

const (
	DefaultBaseURL    = "https://ilinkai.weixin.qq.com"
	DefaultCDNBaseURL = "https://novac2c.cdn.weixin.qq.com/c2c"
	ILinkAppID        = "bot"
	ChannelVersion    = "2.2.0"
	ClientVersionStr  = "131584" // (2<<16)|(2<<8)|0

	EpGetUpdates  = "ilink/bot/getupdates"
	EpSendMessage = "ilink/bot/sendmessage"
	EpSendTyping  = "ilink/bot/sendtyping"
	EpGetConfig   = "ilink/bot/getconfig"
	EpGetUploadURL = "ilink/bot/getuploadurl"
	EpGetBotQR    = "ilink/bot/get_bot_qrcode"
	EpGetQRStatus = "ilink/bot/get_qrcode_status"

	MediaImage = 1
	MediaVideo = 2
	MediaFile  = 3
	MediaVoice = 4

	ItemText  = 1
	ItemImage = 2
	ItemVoice = 3
	ItemFile  = 4
	ItemVideo = 5

	MsgTypeBot     = 2
	MsgStateFinish = 2
	TypingStart    = 1
	TypingStop     = 2
)

type AccountCreds struct {
	AccountID string `json:"account_id"`
	Token     string `json:"token"`
	BaseURL   string `json:"base_url"`
	UserID    string `json:"user_id"`
	SavedAt   string `json:"saved_at"`
}

type Client struct {
	baseURL    string
	cdnBaseURL string
	token      string
	pollHTTP   *http.Client
	apiHTTP    *http.Client
}

func NewClient(baseURL, cdnBaseURL, token, proxyMode string) *Client {
	if baseURL == "" {
		baseURL = DefaultBaseURL
	}
	if cdnBaseURL == "" {
		cdnBaseURL = DefaultCDNBaseURL
	}
	return &Client{
		baseURL:    strings.TrimRight(baseURL, "/"),
		cdnBaseURL: strings.TrimRight(cdnBaseURL, "/"),
		token:      strings.TrimSpace(token),
		pollHTTP:   llm.NewHTTPClient(proxyMode, 45*time.Second),
		apiHTTP:    llm.NewHTTPClient(proxyMode, 20*time.Second),
	}
}

func randomUIN() string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	v := binary.BigEndian.Uint32(b[:])
	return base64.StdEncoding.EncodeToString([]byte(strconv.FormatUint(uint64(v), 10)))
}

func (c *Client) setHeaders(req *http.Request, bodyLen int, withAuth bool) {
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("AuthorizationType", "ilink_bot_token")
	req.Header.Set("X-WECHAT-UIN", randomUIN())
	req.Header.Set("iLink-App-Id", ILinkAppID)
	req.Header.Set("iLink-App-ClientVersion", ClientVersionStr)
	if bodyLen >= 0 {
		req.Header.Set("Content-Length", strconv.Itoa(bodyLen))
	}
	if withAuth && c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
}

func (c *Client) postJSON(ctx context.Context, httpCli *http.Client, endpoint string, payload map[string]any) (map[string]any, error) {
	if payload == nil {
		payload = map[string]any{}
	}
	payload["base_info"] = map[string]any{"channel_version": ChannelVersion}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	u := c.baseURL + "/" + strings.TrimLeft(endpoint, "/")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	c.setHeaders(req, len(raw), true)

	resp, err := httpCli.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("iLink POST %s HTTP %d: %s", endpoint, resp.StatusCode, strings.TrimSpace(string(respBytes)))
	}
	var out map[string]any
	if err := json.Unmarshal(respBytes, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *Client) getJSON(ctx context.Context, baseURL, endpoint string) (map[string]any, error) {
	u := strings.TrimRight(baseURL, "/") + "/" + strings.TrimLeft(endpoint, "/")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("iLink-App-Id", ILinkAppID)
	req.Header.Set("iLink-App-ClientVersion", ClientVersionStr)

	resp, err := c.pollHTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1024*1024))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("iLink GET %s HTTP %d: %s", endpoint, resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *Client) GetUpdates(ctx context.Context, syncBuf string, timeout time.Duration) (map[string]any, error) {
	pctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	resp, err := c.postJSON(pctx, c.pollHTTP, EpGetUpdates, map[string]any{
		"get_updates_buf": syncBuf,
	})
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
			return map[string]any{"ret": float64(0), "msgs": []any{}, "get_updates_buf": syncBuf}, nil
		}
		return nil, err
	}
	return resp, nil
}

func (c *Client) SendText(ctx context.Context, toUserID, text, contextToken, clientID string) (map[string]any, error) {
	msg := map[string]any{
		"from_user_id":  "",
		"to_user_id":    toUserID,
		"client_id":     clientID,
		"message_type":  MsgTypeBot,
		"message_state": MsgStateFinish,
		"item_list": []map[string]any{
			{
				"type":      ItemText,
				"text_item": map[string]any{"text": text},
			},
		},
	}
	if contextToken != "" {
		msg["context_token"] = contextToken
	}
	return c.postJSON(ctx, c.apiHTTP, EpSendMessage, map[string]any{"msg": msg})
}

func (c *Client) GetConfig(ctx context.Context, userID, contextToken string) (string, error) {
	payload := map[string]any{"ilink_user_id": userID}
	if contextToken != "" {
		payload["context_token"] = contextToken
	}
	resp, err := c.postJSON(ctx, c.apiHTTP, EpGetConfig, payload)
	if err != nil {
		return "", err
	}
	ticket, _ := resp["typing_ticket"].(string)
	return ticket, nil
}

func (c *Client) SendTyping(ctx context.Context, userID, ticket string, status int) error {
	if ticket == "" {
		return nil
	}
	_, err := c.postJSON(ctx, c.apiHTTP, EpSendTyping, map[string]any{
		"ilink_user_id": userID,
		"typing_ticket": ticket,
		"status":        status,
	})
	return err
}

// DownloadAndDecryptMedia downloads encrypted media from WeChat CDN and decrypts AES-128-ECB.
func (c *Client) DownloadAndDecryptMedia(ctx context.Context, encryptQueryParam, aesKeyB64, fullURL string) ([]byte, error) {
	var target string
	if encryptQueryParam != "" {
		target = c.cdnBaseURL + "/download?encrypted_query_param=" + url.QueryEscape(encryptQueryParam)
	} else if fullURL != "" {
		u, err := url.Parse(fullURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
			return nil, fmt.Errorf("invalid media url")
		}
		target = fullURL
	} else {
		return nil, fmt.Errorf("missing media url")
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.apiHTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("media download HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 25*1024*1024))
	if err != nil {
		return nil, err
	}
	if aesKeyB64 == "" {
		return raw, nil
	}
	key, err := ParseAESKey(aesKeyB64)
	if err != nil {
		return nil, err
	}
	return DecryptAES128ECB(raw, key)
}

func ParseAESKey(b64 string) ([]byte, error) {
	decoded, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return nil, err
	}
	if len(decoded) == 16 {
		return decoded, nil
	}
	if len(decoded) == 32 {
		if hexBytes, err := hex.DecodeString(string(decoded)); err == nil && len(hexBytes) == 16 {
			return hexBytes, nil
		}
	}
	return nil, fmt.Errorf("unexpected aes_key decoded length %d", len(decoded))
}

func DecryptAES128ECB(ciphertext, key []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	bs := block.BlockSize()
	if len(ciphertext) == 0 || len(ciphertext)%bs != 0 {
		return nil, fmt.Errorf("invalid ciphertext length %d", len(ciphertext))
	}
	out := make([]byte, len(ciphertext))
	for i := 0; i < len(ciphertext); i += bs {
		block.Decrypt(out[i:i+bs], ciphertext[i:i+bs])
	}
	pad := int(out[len(out)-1])
	if pad >= 1 && pad <= bs && pad <= len(out) {
		valid := true
		for i := len(out) - pad; i < len(out); i++ {
			if int(out[i]) != pad {
				valid = false
				break
			}
		}
		if valid {
			return out[:len(out)-pad], nil
		}
	}
	return out, nil
}

func EncryptAES128ECB(plaintext, key []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	bs := block.BlockSize()
	pad := bs - (len(plaintext) % bs)
	padded := make([]byte, len(plaintext)+pad)
	copy(padded, plaintext)
	for i := len(plaintext); i < len(padded); i++ {
		padded[i] = byte(pad)
	}
	out := make([]byte, len(padded))
	for i := 0; i < len(padded); i += bs {
		block.Encrypt(out[i:i+bs], padded[i:i+bs])
	}
	return out, nil
}

func isImageExt(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".jpg", ".jpeg", ".png", ".gif", ".webp", ".bmp":
		return true
	default:
		return false
	}
}

func isVideoExt(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".mp4", ".mov", ".avi", ".mkv", ".webm":
		return true
	default:
		return false
	}
}

// SendMediaFile encrypts a local image/video/file with AES-128-ECB, uploads to WeChat CDN, and delivers via iLink sendmessage.
func (c *Client) SendMediaFile(ctx context.Context, toUserID, filePath, caption, contextToken string) error {
	plaintext, err := os.ReadFile(filePath)
	if err != nil {
		return err
	}
	if len(plaintext) == 0 {
		return fmt.Errorf("file %s is empty", filePath)
	}

	var filekeyBuf [16]byte
	var aesKey [16]byte
	_, _ = rand.Read(filekeyBuf[:])
	_, _ = rand.Read(aesKey[:])
	filekey := hex.EncodeToString(filekeyBuf[:])
	aesKeyHex := hex.EncodeToString(aesKey[:])

	rawSize := len(plaintext)
	md5Sum := md5.Sum(plaintext)
	rawMD5 := hex.EncodeToString(md5Sum[:])
	paddedSize := ((rawSize + 16) / 16) * 16

	mediaType := MediaFile
	if isImageExt(filePath) {
		mediaType = MediaImage
	} else if isVideoExt(filePath) {
		mediaType = MediaVideo
	}

	upResp, err := c.postJSON(ctx, c.apiHTTP, EpGetUploadURL, map[string]any{
		"filekey":       filekey,
		"media_type":    mediaType,
		"to_user_id":    toUserID,
		"rawsize":       rawSize,
		"rawfilemd5":    rawMD5,
		"filesize":      paddedSize,
		"no_need_thumb": true,
		"aeskey":        aesKeyHex,
	})
	if err != nil {
		return fmt.Errorf("getuploadurl: %w", err)
	}

	uploadURL, _ := upResp["upload_full_url"].(string)
	if uploadURL == "" {
		uploadParam, _ := upResp["upload_param"].(string)
		if uploadParam == "" {
			return fmt.Errorf("getuploadurl missing upload_url/upload_param: %v", upResp)
		}
		uploadURL = c.cdnBaseURL + "/upload?encrypted_query_param=" + url.QueryEscape(uploadParam) + "&filekey=" + url.QueryEscape(filekey)
	}

	ciphertext, err := EncryptAES128ECB(plaintext, aesKey[:])
	if err != nil {
		return err
	}

	upReq, err := http.NewRequestWithContext(ctx, http.MethodPost, uploadURL, bytes.NewReader(ciphertext))
	if err != nil {
		return err
	}
	upReq.Header.Set("Content-Type", "application/octet-stream")
	cdnResp, err := c.apiHTTP.Do(upReq)
	if err != nil {
		return fmt.Errorf("CDN upload: %w", err)
	}
	encParam := cdnResp.Header.Get("x-encrypted-param")
	cdnBody, _ := io.ReadAll(io.LimitReader(cdnResp.Body, 1024))
	cdnResp.Body.Close()
	if cdnResp.StatusCode != 200 || encParam == "" {
		return fmt.Errorf("CDN upload HTTP %d (x-encrypted-param=%q): %s", cdnResp.StatusCode, encParam, strings.TrimSpace(string(cdnBody)))
	}

	// iLink expects aes_key as base64(hex_string)
	aesKeyForAPI := base64.StdEncoding.EncodeToString([]byte(aesKeyHex))
	mediaBlock := map[string]any{
		"encrypt_query_param": encParam,
		"aes_key":             aesKeyForAPI,
		"encrypt_type":        1,
	}

	var item map[string]any
	switch mediaType {
	case MediaImage:
		item = map[string]any{
			"type": ItemImage,
			"image_item": map[string]any{
				"media":    mediaBlock,
				"mid_size": len(ciphertext),
			},
		}
	case MediaVideo:
		item = map[string]any{
			"type": ItemVideo,
			"video_item": map[string]any{
				"media":       mediaBlock,
				"video_size":  len(ciphertext),
				"play_length": 0,
				"video_md5":   rawMD5,
			},
		}
	default:
		item = map[string]any{
			"type": ItemFile,
			"file_item": map[string]any{
				"media":     mediaBlock,
				"file_name": filepath.Base(filePath),
				"len":       strconv.Itoa(rawSize),
			},
		}
	}

	if strings.TrimSpace(caption) != "" {
		_, _ = c.SendText(ctx, toUserID, caption, contextToken, fmt.Sprintf("pigo-cap-%d", time.Now().UnixNano()))
	}

	msg := map[string]any{
		"from_user_id":  "",
		"to_user_id":    toUserID,
		"client_id":     fmt.Sprintf("pigo-media-%d", time.Now().UnixNano()),
		"message_type":  MsgTypeBot,
		"message_state": MsgStateFinish,
		"item_list":     []map[string]any{item},
	}
	if contextToken != "" {
		msg["context_token"] = contextToken
	}

	resp, err := c.postJSON(ctx, c.apiHTTP, EpSendMessage, map[string]any{"msg": msg})
	if err != nil {
		return err
	}
	ret, _ := resp["ret"].(float64)
	errcode, _ := resp["errcode"].(float64)
	if (ret != 0 || errcode != 0) && contextToken != "" {
		// Stale-session fallback: retry once without context_token
		delete(msg, "context_token")
		msg["client_id"] = fmt.Sprintf("pigo-media-%d", time.Now().UnixNano())
		resp, err = c.postJSON(ctx, c.apiHTTP, EpSendMessage, map[string]any{"msg": msg})
		if err != nil {
			return err
		}
		ret, _ = resp["ret"].(float64)
		errcode, _ = resp["errcode"].(float64)
	}
	if ret != 0 || errcode != 0 {
		return fmt.Errorf("iLink send media ret=%v errcode=%v errmsg=%v", resp["ret"], resp["errcode"], resp["errmsg"])
	}
	return nil
}

// QRLogin runs interactive terminal QR login against iLink and returns saved credentials.
func QRLogin(ctx context.Context, homeDir, proxyMode string) (*AccountCreds, error) {
	c := NewClient(DefaultBaseURL, DefaultCDNBaseURL, "", proxyMode)
	fetchQR := func() (string, string, error) {
		resp, err := c.getJSON(ctx, DefaultBaseURL, EpGetBotQR+"?bot_type=3")
		if err != nil {
			return "", "", err
		}
		qr, _ := resp["qrcode"].(string)
		qrURL, _ := resp["qrcode_img_content"].(string)
		if qr == "" {
			return "", "", fmt.Errorf("empty qrcode in response")
		}
		return qr, qrURL, nil
	}

	qrVal, qrURL, err := fetchQR()
	if err != nil {
		return nil, err
	}

	fmt.Println("\n请使用微信扫描以下二维码登录 iLink Bot：")
	if qrURL != "" {
		fmt.Println("二维码链接:", qrURL)
		qrterminal.GenerateHalfBlock(qrURL, qrterminal.L, os.Stdout)
	} else {
		qrterminal.GenerateHalfBlock(qrVal, qrterminal.L, os.Stdout)
	}

	curBase := DefaultBaseURL
	refreshes := 0
	deadline := time.Now().Add(8 * time.Minute)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		resp, err := c.getJSON(ctx, curBase, EpGetQRStatus+"?qrcode="+url.QueryEscape(qrVal))
		if err != nil {
			time.Sleep(1500 * time.Millisecond)
			continue
		}
		status, _ := resp["status"].(string)
		switch status {
		case "wait", "":
			fmt.Print(".")
		case "scaned":
			fmt.Println("\n已扫码，请在手机微信中确认登录...")
		case "scaned_but_redirect":
			if host, _ := resp["redirect_host"].(string); host != "" {
				curBase = "https://" + host
			}
		case "expired":
			refreshes++
			if refreshes > 3 {
				return nil, fmt.Errorf("QR code expired too many times")
			}
			fmt.Printf("\n二维码已过期，正在刷新 (%d/3)...\n", refreshes)
			qrVal, qrURL, err = fetchQR()
			if err != nil {
				return nil, err
			}
			if qrURL != "" {
				fmt.Println("二维码链接:", qrURL)
				qrterminal.GenerateHalfBlock(qrURL, qrterminal.L, os.Stdout)
			}
		case "confirmed":
			botID, _ := resp["ilink_bot_id"].(string)
			token, _ := resp["bot_token"].(string)
			baseURL, _ := resp["baseurl"].(string)
			userID, _ := resp["ilink_user_id"].(string)
			if baseURL == "" {
				baseURL = DefaultBaseURL
			}
			if botID == "" || token == "" {
				return nil, fmt.Errorf("QR confirmed but missing bot credentials")
			}
			creds := &AccountCreds{
				AccountID: botID,
				Token:     token,
				BaseURL:   baseURL,
				UserID:    userID,
				SavedAt:   time.Now().UTC().Format(time.RFC3339),
			}
			dir := filepath.Join(homeDir, "weixin")
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return nil, err
			}
			b, _ := json.MarshalIndent(creds, "", "  ")
			if err := os.WriteFile(filepath.Join(dir, "account.json"), b, 0o600); err != nil {
				return nil, err
			}
			fmt.Printf("\n微信登录成功！account_id=%s\n", creds.AccountID)
			return creds, nil
		}
		time.Sleep(1 * time.Second)
	}
	return nil, fmt.Errorf("QR login timed out")
}
