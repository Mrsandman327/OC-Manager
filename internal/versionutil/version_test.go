package versionutil

import "testing"

// TestNormalize 验证版本号归一化：去空白、去 v/V 前缀，保留预发布后缀。
func TestNormalize(t *testing.T) {
	cases := map[string]string{
		"v2.1.4":                 "2.1.4",
		" V2.1.4 ":               "2.1.4",
		"2.1.4":                  "2.1.4",
		"0.0.0-dev-202609280537": "0.0.0-dev-202609280537",
	}
	for in, want := range cases {
		if got := Normalize(in); got != want {
			t.Errorf("Normalize(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestParse 验证版本号解析：缺失段补 0，非数字段截断，预发布后缀单独返回。
func TestParse(t *testing.T) {
	nums, pre := Parse("v1.2.3-beta.4")
	if nums != [3]int{1, 2, 3} || pre != "beta.4" {
		t.Errorf("Parse(1.2.3-beta.4) = %v %q", nums, pre)
	}
	nums, pre = Parse("2.1")
	if nums != [3]int{2, 1, 0} || pre != "" {
		t.Errorf("Parse(2.1) = %v %q", nums, pre)
	}
}

// TestCompare 验证语义化版本比较：数字段、预发布版本低于同号正式版。
func TestCompare(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"2.1.4", "2.1.4", 0},
		{"v2.1.4", "2.1.4", 0},
		{"2.1.4", "2.1.5", -1},
		{"2.2.0", "2.1.9", 1},
		{"2.0.0-beta", "2.0.0", -1},
		{"2.0.0", "2.0.0-beta", 1},
		{"2.0.0-rc1", "2.0.0-rc2", -1},
	}
	for _, c := range cases {
		if got := Compare(c.a, c.b); got != c.want {
			t.Errorf("Compare(%q, %q) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
}
