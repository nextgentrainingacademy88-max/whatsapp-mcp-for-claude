package main

// Downloading a file the phone re-uploaded after a media retry.
//
// When an old file's signed link has expired, requestMediaReupload asks your phone to upload it
// again. The phone encrypts it afresh, so the ciphertext no longer matches the file_enc_sha256 stored
// with the message and whatsmeow's own download refuses it ("hash of media ciphertext doesn't match").
// Here the file is accepted when the checks that prove it is the same file pass instead:
//   1. the HMAC made with the message's own media key (only sender and receiver know it), and
//   2. after decryption, the SHA-256 of the plaintext equals file_sha256 stored with the message.

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/util/cbcutil"
	"go.mau.fi/whatsmeow/util/hkdfutil"
)

const mediaMACLength = 10
const maxReuploadBytes = 512 << 20

var mmsTypes = map[whatsmeow.MediaType]string{
	whatsmeow.MediaImage:    "image",
	whatsmeow.MediaVideo:    "video",
	whatsmeow.MediaAudio:    "audio",
	whatsmeow.MediaDocument: "document",
}

// decryptVerifiedMedia checks the HMAC and the plaintext hash; it never trusts the ciphertext hash.
func decryptVerifiedMedia(data, mediaKey, fileSHA256 []byte, mediaType whatsmeow.MediaType) ([]byte, error) {
	if len(data) <= mediaMACLength {
		return nil, errors.New("downloaded file is too short")
	}
	if len(mediaKey) != 32 || len(fileSHA256) != 32 {
		return nil, errors.New("message has no usable media key or file hash")
	}
	expanded := hkdfutil.SHA256(mediaKey, nil, []byte(mediaType), 112)
	iv, cipherKey, macKey := expanded[:16], expanded[16:48], expanded[48:80]
	ciphertext, mac := data[:len(data)-mediaMACLength], data[len(data)-mediaMACLength:]
	h := hmac.New(sha256.New, macKey)
	h.Write(iv)
	h.Write(ciphertext)
	if !hmac.Equal(h.Sum(nil)[:mediaMACLength], mac) {
		return nil, errors.New("re-uploaded file failed the HMAC check")
	}
	plain, err := cbcutil.Decrypt(cipherKey, iv, ciphertext)
	if err != nil {
		return nil, fmt.Errorf("could not decrypt the re-uploaded file: %v", err)
	}
	if sum := sha256.Sum256(plain); !hmac.Equal(sum[:], fileSHA256) {
		return nil, errors.New("re-uploaded file is not the same file (plaintext hash differs)")
	}
	return plain, nil
}

// downloadReuploaded fetches the re-uploaded file from WhatsApp's media server and verifies it.
// newSecret is the message_secret from the phone's retry answer: some phones re-encrypt with it.
func downloadReuploaded(ctx context.Context, directPath string, fileEncSHA256, fileSHA256, mediaKey, newSecret []byte, mediaType whatsmeow.MediaType) ([]byte, error) {
	u := fmt.Sprintf("https://mmg.whatsapp.net%s&hash=%s&mms-type=%s&__wa-mms=",
		directPath, base64.URLEncoding.EncodeToString(fileEncSHA256), mmsTypes[mediaType])
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Origin", "https://web.whatsapp.com")
	req.Header.Set("Referer", "https://web.whatsapp.com/")
	resp, err := (&http.Client{Timeout: 120 * time.Second}).Do(req)
	if err != nil {
		return nil, fmt.Errorf("download of the re-uploaded file failed: %T", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("download of the re-uploaded file failed with status %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxReuploadBytes+1))
	if err != nil {
		return nil, fmt.Errorf("download of the re-uploaded file broke off: %T", err)
	}
	if len(data) > maxReuploadBytes {
		return nil, errors.New("re-uploaded file is larger than 512 MB")
	}
	plain, err := decryptVerifiedMedia(data, mediaKey, fileSHA256, mediaType)
	if err != nil && len(newSecret) == 32 {
		if p2, err2 := decryptVerifiedMedia(data, newSecret, fileSHA256, mediaType); err2 == nil {
			fmt.Println("MEDIA reupload decrypted with the retry message secret")
			return p2, nil
		}
	}
	if err != nil {
		fmt.Printf("MEDIA reupload verify failed: %v (secret len=%d, body len=%d)\n", err, len(newSecret), len(data))
	}
	return plain, err
}
