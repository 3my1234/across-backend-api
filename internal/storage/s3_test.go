package storage

import (
	"across/backend/internal/config"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

func TestPrivateEvidenceNeverUsesPublicCDNURL(t *testing.T) {
	s := NewS3(config.Config{AWSRegion: "us-east-1", S3BucketName: "synthetic", AssetsCDNBase: "https://media.example.test", PublicBaseURL: "https://api.example.test"})
	private := "private/providers/owner/verification/evidence/face.jpg"
	raw := s.ObjectURL(private)
	if strings.Contains(raw, "media.example.test") || strings.Contains(raw, "/public/images/view/") || s.KeyFromURL(raw) != private {
		t.Fatal("private evidence became a public cache URL")
	}
	if s.ObjectURL("user-uploads/public.jpg") != "https://media.example.test/user-uploads/public.jpg" {
		t.Fatal("public image CDN contract changed")
	}
}

func TestSizedVideoUploadSignatureBindsExactLength(t *testing.T) {
	s := NewS3(config.Config{AWSRegion: "eu-north-1", AWSAccessKeyID: "synthetic-key", AWSSecretAccessKey: "synthetic-secret", S3BucketName: "synthetic-bucket"})
	if _, err := s.PresignPutSized("private/video.mp4", "video/mp4", time.Minute, 0); err == nil {
		t.Fatal("unbounded upload allowed")
	}
	first, err := s.PresignPutSized("private/video.mp4", "video/mp4", time.Minute, 100)
	if err != nil {
		t.Fatal(err)
	}
	second, err := s.PresignPutSized("private/video.mp4", "video/mp4", time.Minute, 101)
	if err != nil {
		t.Fatal(err)
	}
	a, _ := url.Parse(first)
	b, _ := url.Parse(second)
	if a.Query().Get("X-Amz-SignedHeaders") != "content-length;content-type;host" {
		t.Fatal("size not signed")
	}
	if a.Query().Get("X-Amz-Signature") == b.Query().Get("X-Amz-Signature") {
		t.Fatal("changing content length did not change signature")
	}
	legacy, err := s.PresignPut("public/image.jpg", "image/jpeg", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(legacy)
	if u.Query().Get("X-Amz-SignedHeaders") != "content-type;host" {
		t.Fatal("existing image upload contract changed")
	}
}

func TestR2UsesItsOwnAddressAndAnyFileType(t *testing.T) {
	cfg := config.Config{CloudflareAccountID: "0123456789abcdef0123456789abcdef", R2AccessKeyID: "synthetic-key", R2SecretAccessKey: "synthetic-secret"}
	r2 := NewR2(cfg, "atl-uploads", "")
	raw, err := r2.PresignPutSizedAnyType("r2/p/v", time.Hour, 100)
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(raw)
	if u.Host != "0123456789abcdef0123456789abcdef.r2.cloudflarestorage.com" || u.Path != "/atl-uploads/r2/p/v" {
		t.Fatalf("wrong R2 address %s", raw)
	}
	if u.Query().Get("X-Amz-SignedHeaders") != "content-length;host" || !strings.Contains(u.Query().Get("X-Amz-Credential"), "/auto/s3/aws4_request") {
		t.Fatalf("R2 upload must bind the size but not the file type: %s", raw)
	}
	public := NewR2(cfg, "atl-videos", "https://videos.example.test/")
	if public.ObjectURL("v/p/v/master.m3u8") != "https://videos.example.test/v/p/v/master.m3u8" {
		t.Fatal("public video address changed")
	}
	if err := public.DeletePrefix(nil, nil, "v/"); err == nil {
		t.Fatal("a short folder must never be deleted")
	}
	if err := public.DeletePrefix(nil, nil, "v/p/v"); err == nil {
		t.Fatal("a folder without a closing slash could match other videos")
	}
}

// TestR2SignatureDump prints fixed-time signed links for a cross-check with Amazon's
// own signing library. Run with SIG_DUMP=1.
func TestR2SignatureDump(t *testing.T) {
	if os.Getenv("SIG_DUMP") == "" {
		t.Skip("cross-check only")
	}
	signingNow = func() time.Time { return time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC) }
	defer func() { signingNow = time.Now }()
	r2 := NewR2(config.Config{CloudflareAccountID: "0123456789abcdef0123456789abcdef", R2AccessKeyID: "AKIDEXAMPLE", R2SecretAccessKey: "wJalrXUtnFEMI/K7MDENG+bPxRfiCYEXAMPLEKEY"}, "atl-uploads", "")
	get, _ := r2.ObjectGetURL("r2/p/v", time.Minute)
	put, _ := r2.PresignPutSizedAnyType("r2/p/v", time.Hour, 100)
	typed, _ := r2.PresignPut("v/p/v/master.m3u8", "application/vnd.apple.mpegurl", time.Minute)
	fmt.Println("GET " + get)
	fmt.Println("PUT " + put)
	fmt.Println("TYPED " + typed)
	list, _ := r2.listURL("v/p/v/")
	fmt.Println("LIST " + list)
}
