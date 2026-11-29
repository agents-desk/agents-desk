package conversation

import "testing"

// TestParseFFprobeJSON 验证 ffprobe JSON 在横屏、tags.rotate 竖屏、side_data 负角度竖屏及 180° 旋转下的宽高与时长解析。
func TestParseFFprobeJSON(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		raw       string
		wantW     int
		wantH     int
		wantDurMs int
	}{
		{
			name:      "landscape",
			raw:       `{"streams":[{"width":1920,"height":1080,"duration":"12.345"}],"format":{"duration":"12.345"}}`,
			wantW:     1920,
			wantH:     1080,
			wantDurMs: 12345,
		},
		{
			name:      "portrait_tag_rotate_90",
			raw:       `{"streams":[{"width":1920,"height":1080,"tags":{"rotate":"90"}}],"format":{"duration":"5.5"}}`,
			wantW:     1080,
			wantH:     1920,
			wantDurMs: 5500,
		},
		{
			name:      "portrait_side_data_minus_90",
			raw:       `{"streams":[{"width":1920,"height":1080,"side_data_list":[{"rotation":-90}]}],"format":{"duration":"8.0"}}`,
			wantW:     1080,
			wantH:     1920,
			wantDurMs: 8000,
		},
		{
			name:      "upside_down_180_no_swap",
			raw:       `{"streams":[{"width":1280,"height":720,"side_data_list":[{"rotation":180}]}],"format":{"duration":"3.0"}}`,
			wantW:     1280,
			wantH:     720,
			wantDurMs: 3000,
		},
		{
			name:      "fallback_stream_duration",
			raw:       `{"streams":[{"width":640,"height":480,"duration":"2.25"}],"format":{}}`,
			wantW:     640,
			wantH:     480,
			wantDurMs: 2250,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			w, h, dur := parseFFprobeJSON([]byte(tc.raw))
			if w != tc.wantW || h != tc.wantH || dur != tc.wantDurMs {
				t.Fatalf("parseFFprobeJSON() = (%d, %d, %d), want (%d, %d, %d)", w, h, dur, tc.wantW, tc.wantH, tc.wantDurMs)
			}
		})
	}
}
