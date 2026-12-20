package controllers

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestR2RungsFollowTheOriginalSize(t *testing.T) {
	cases := map[int][]int{200: {0}, 360: {0}, 500: {0}, 540: {0, 1}, 719: {0, 1}, 720: {0, 1, 2}, 1079: {0, 1, 2}, 1080: {0, 1, 2, 3}, 2160: {0, 1, 2, 3}}
	for short, want := range cases {
		if got := r2RungsFor(short); !reflect.DeepEqual(got, want) {
			t.Errorf("short side %d: got %v want %v", short, got, want)
		}
	}
}

func TestR2OnlyForAppsThatOfferASingleUpload(t *testing.T) {
	if offersPut(nil) || offersPut([]string{"resumable"}) || !offersPut([]string{"resumable", "put"}) {
		t.Fatal("put must be offered by the app before R2 is used")
	}
}

func TestR2VideoFolderIsExactlyOneVideo(t *testing.T) {
	provider, video := "0b8f7f5e-5a43-4e43-9a8e-8f3b4ad1c001", "6d1e6b8a-2b7a-4b1c-9c55-0d7b7f1a2002"
	got, ok := r2VideoPrefix("r2/" + provider + "/" + video)
	if !ok || got != "v/"+provider+"/"+video+"/" {
		t.Fatalf("got %q %v", got, ok)
	}
	for _, bad := range []string{"stream/" + provider + "/" + video, "r2/" + provider, "r2/" + provider + "/", "r2/" + provider + "/../x", "r2/x/" + video, "r2/" + provider + "/" + video + "/extra"} {
		if _, ok := r2VideoPrefix(bad); ok {
			t.Errorf("%q must not map to a folder", bad)
		}
	}
}

func TestR2OutputPublishesPlaylistsLast(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"master.m3u8", "poster.jpg", "360p/index.m3u8", "360p/s000.ts", "720p/s001.ts", "720p/index.m3u8"} {
		target := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	files, total, err := listOutput(root)
	if err != nil || total != 6 {
		t.Fatalf("%v %d", err, total)
	}
	want := []string{"360p/s000.ts", "720p/s001.ts", "poster.jpg", "360p/index.m3u8", "720p/index.m3u8", "master.m3u8"}
	if !reflect.DeepEqual(files, want) {
		t.Fatalf("got %v", files)
	}
	if hlsMime("a/index.m3u8") != "application/vnd.apple.mpegurl" || hlsMime("a/s000.ts") != "video/mp2t" || hlsMime("poster.jpg") != "image/jpeg" {
		t.Fatal("wrong content types")
	}
}

// makeSample writes a test video with ffmpeg's built-in pattern (and a tone when sound is wanted).
func makeSample(t *testing.T, dir, name string, width, height, seconds int, sound bool, rotate int) string {
	t.Helper()
	target := filepath.Join(dir, name)
	args := []string{"-v", "error", "-y", "-f", "lavfi", "-i", "testsrc2=size=" + strconv.Itoa(width) + "x" + strconv.Itoa(height) + ":rate=30:duration=" + strconv.Itoa(seconds)}
	if sound {
		args = append(args, "-f", "lavfi", "-i", "sine=frequency=440:duration="+strconv.Itoa(seconds))
	}
	args = append(args, "-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p")
	if sound {
		args = append(args, "-c:a", "aac", "-shortest")
	}
	args = append(args, target)
	if out, err := exec.Command("ffmpeg", args...).CombinedOutput(); err != nil {
		t.Fatalf("sample: %v %s", err, out)
	}
	if rotate != 0 {
		// Phones store portrait video as landscape pictures plus a rotation note.
		rotated := filepath.Join(dir, "rot-"+name)
		if out, err := exec.Command("ffmpeg", "-v", "error", "-y", "-display_rotation", strconv.Itoa(rotate), "-i", target, "-c", "copy", rotated).CombinedOutput(); err != nil {
			t.Fatalf("rotate: %v %s", err, out)
		}
		return rotated
	}
	return target
}

func TestR2ConverterMakesSizesLogoPosterAndRefusesLongVideos(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	dir := t.TempDir()
	cases := []struct {
		name                   string
		width, height, seconds int
		sound                  bool
		rotate                 int
		folders                []string
		long                   bool
	}{
		{"portrait.mp4", 1080, 1920, 20, true, 0, []string{"360p", "540p", "720p", "1080p"}, false},
		{"landscape.mp4", 1280, 720, 12, false, 0, []string{"360p", "540p", "720p"}, false},
		{"tiny.mp4", 320, 240, 6, true, 0, []string{"360p"}, false},
		{"mid.mp4", 960, 600, 6, true, 0, []string{"360p", "540p"}, false},
		{"phone.mp4", 1920, 1080, 8, true, 90, []string{"360p", "540p", "720p", "1080p"}, false},
		{"long.mp4", 640, 360, 65, false, 0, nil, true},
	}
	for _, c := range cases {
		input := makeSample(t, dir, c.name, c.width, c.height, c.seconds, c.sound, c.rotate)
		output := filepath.Join(dir, "out-"+c.name)
		started := time.Now()
		duration, err := processR2Video(context.Background(), input, output, 60)
		if c.long {
			if err == nil {
				t.Errorf("%s: a %d-second video must be refused", c.name, c.seconds)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if duration < float64(c.seconds)-0.5 || duration > float64(c.seconds)+0.5 {
			t.Errorf("%s: duration %.2f", c.name, duration)
		}
		master, err := os.ReadFile(filepath.Join(output, "master.m3u8"))
		if err != nil {
			t.Fatal(err)
		}
		for _, folder := range c.folders {
			if !strings.Contains(string(master), folder+"/index.m3u8") {
				t.Errorf("%s: master lacks %s:\n%s", c.name, folder, master)
			}
		}
		if strings.Count(string(master), "index.m3u8") != len(c.folders) {
			t.Errorf("%s: want %d sizes:\n%s", c.name, len(c.folders), master)
		}
		if info, err := os.Stat(filepath.Join(output, "poster.jpg")); err != nil || info.Size() < 1000 {
			t.Errorf("%s: poster missing", c.name)
		}
		files, total, err := listOutput(output)
		if err != nil {
			t.Fatal(err)
		}
		// Portrait stays portrait: the 720p size of a phone video is 720 wide, the 1080p one 1080.
		if c.rotate != 0 || c.height > c.width {
			for folder, want := range map[string]string{"720p": "720,1280", "1080p": "1080,1920"} {
				out, _ := exec.Command("ffprobe", "-v", "error", "-select_streams", "v:0", "-show_entries", "stream=width,height", "-of", "csv=p=0", filepath.Join(output, folder, "index.m3u8")).Output()
				if strings.TrimSpace(string(out)) != want {
					t.Errorf("%s: %s size is %q, want %s", c.name, folder, strings.TrimSpace(string(out)), want)
				}
			}
		}
		t.Logf("%s: %d files, %.1f MB, %.1f s to convert", c.name, len(files), float64(total)/1e6, time.Since(started).Seconds())
	}
}
