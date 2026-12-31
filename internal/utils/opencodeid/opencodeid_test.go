package opencodeid

import (
	"regexp"
	"strings"
	"testing"
)

func TestGenerateProjectID(t *testing.T) {
	first, err := GenerateProjectID()
	if err != nil {
		t.Fatal(err)
	}
	second, err := GenerateProjectID()
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`^[0-9a-f]{40}$`).MatchString(first) {
		t.Fatalf("随机 project ID 格式错误: %q", first)
	}
	if first == second {
		t.Fatalf("连续生成的 project ID 不应相同: %q", first)
	}
}

func TestProjectIDForLane(t *testing.T) {
	commit := "0123456789abcdef0123456789abcdef01234567"
	cases := []struct {
		signal string
		want   string
	}{
		{"global", "global"},
		{commit, commit},
		{"", "global"},
		{"prj_abc", "global"},
		{strings.ToUpper(commit), "global"},
		{"global ", "global"},
	}
	for _, tc := range cases {
		if got := ProjectIDForLane(tc.signal); got != tc.want {
			t.Fatalf("ProjectIDForLane(%q) = %q, 期望 %q", tc.signal, got, tc.want)
		}
	}
}

// TestDerivedProjectID 锁定按渠道派生的 project 号: 40 位小写 hex 且稳定。
func TestDerivedProjectID(t *testing.T) {
	first := DerivedProjectID(7)
	if len(first) != 40 {
		t.Fatalf("project 号应为 40 位, 实际 %q", first)
	}
	if strings.Trim(first, "0123456789abcdef") != "" {
		t.Fatalf("project 号应为小写 hex, 实际 %q", first)
	}
	if again := DerivedProjectID(7); again != first {
		t.Fatalf("同渠道应稳定: %q != %q", first, again)
	}
	if other := DerivedProjectID(8); other == first {
		t.Fatalf("不同渠道应不同: %q", other)
	}
}
