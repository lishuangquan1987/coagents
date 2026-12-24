package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func feedTestLine(t *testing.T, m FeedMessage) string {
	t.Helper()
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("marshal feed message: %v", err)
	}
	return string(b)
}

func feedTestMessage(id string, seq uint64, body string) FeedMessage {
	return FeedMessage{
		ID: id, Seq: seq, Time: time.Date(2026, 12, 24, 10, 0, int(seq), 0, time.UTC),
		Member: "user", Kind: "user-input", Body: body,
	}
}

func writeRawFeedForTest(t *testing.T, s *Store, runID, raw string) string {
	t.Helper()
	if err := s.ensureRunDirs(runID); err != nil {
		t.Fatalf("ensureRunDirs(%s): %v", runID, err)
	}
	p := filepath.Join(s.RunDir(runID), "feed.jsonl")
	if err := os.WriteFile(p, []byte(raw), 0o600); err != nil {
		t.Fatalf("write raw feed.jsonl: %v", err)
	}
	return p
}

// TestReadFeedEmptyAndValidLines 空文件/仅空行/正常多行/CRLF 文件行为保持：全部成功读出，不误报损坏。
func TestReadFeedEmptyAndValidLines(t *testing.T) {
	s, _ := openTestStore(t)

	emptyRun := "run-feed-empty"
	if err := s.ensureRunDirs(emptyRun); err != nil {
		t.Fatalf("ensureRunDirs: %v", err)
	}
	got, err := s.ReadFeed(emptyRun)
	if err != nil || len(got) != 0 {
		t.Fatalf("空 feed 应返回空消息、nil: got=%v err=%v", got, err)
	}

	blankRun := "run-feed-blank"
	writeRawFeedForTest(t, s, blankRun, "\n  \n\t\n\n")
	got, err = s.ReadFeed(blankRun)
	if err != nil || len(got) != 0 {
		t.Fatalf("仅空行 feed 应返回空消息、nil: got=%v err=%v", got, err)
	}

	validRun := "run-feed-valid"
	msgs := []FeedMessage{
		feedTestMessage("m-1", 1, "第一条\n保留换行"),
		feedTestMessage("m-2", 2, "第二条 保留空格  "),
		feedTestMessage("m-3", 3, "第三条 αβγ"),
	}
	raw := ""
	for _, m := range msgs {
		raw += feedTestLine(t, m) + "\n"
	}
	writeRawFeedForTest(t, s, validRun, raw)
	got, err = s.ReadFeed(validRun)
	if err != nil {
		t.Fatalf("正常多行 feed 读取失败: %v", err)
	}
	if len(got) != len(msgs) {
		t.Fatalf("正常多行消息数: got=%d want=%d", len(got), len(msgs))
	}
	for i := range msgs {
		if got[i].ID != msgs[i].ID || got[i].Seq != msgs[i].Seq || got[i].Body != msgs[i].Body || got[i].Kind != msgs[i].Kind || got[i].Member != msgs[i].Member {
			t.Fatalf("第 %d 条消息字段不一致: got=%+v want=%+v", i+1, got[i], msgs[i])
		}
	}

	// CRLF 正常行（\r 由既有 TrimSpace 处理）不得被误判为损坏。
	crlfRun := "run-feed-crlf"
	crlfRaw := strings.Join([]string{
		feedTestLine(t, feedTestMessage("c-1", 1, "CRLF 第一条")),
		feedTestLine(t, feedTestMessage("c-2", 2, "CRLF 第二条")),
	}, "\r\n") + "\r\n"
	writeRawFeedForTest(t, s, crlfRun, crlfRaw)
	got, err = s.ReadFeed(crlfRun)
	if err != nil || len(got) != 2 || got[0].Body != "CRLF 第一条" || got[1].Body != "CRLF 第二条" {
		t.Fatalf("CRLF 正常 feed 读取错误: got=%+v err=%v", got, err)
	}

	// 不存在的 run（无 feed 文件）保持空消息、nil（既有 os.ErrNotExist 语义）。
	got, err = s.ReadFeed("run-feed-never-created")
	if err != nil || len(got) != 0 {
		t.Fatalf("不存在 feed 文件应返回空消息、nil: got=%v err=%v", got, err)
	}
}

// TestReadFeedMiddleCorruptLineReturnsError 中间坏行后仍跟合法行：不得静默截断前缀或吞掉后续消息。
func TestReadFeedMiddleCorruptLineReturnsError(t *testing.T) {
	s, _ := openTestStore(t)
	runID := "run-feed-middle-corrupt"
	raw := feedTestLine(t, feedTestMessage("m-1", 1, "坏行前合法消息")) + "\n" +
		`{"id":"m-2","member":"user","kind":"user-input","body":` + "\n" +
		feedTestLine(t, feedTestMessage("m-3", 3, "坏行后合法消息")) + "\n"
	writeRawFeedForTest(t, s, runID, raw)

	got, err := s.ReadFeed(runID)
	if err == nil {
		t.Fatalf("中间坏行必须返回错误，不能返回截断前缀; got=%+v", got)
	}
	if !errors.Is(err, ErrFeedCorrupt) {
		t.Fatalf("错误必须包装 ErrFeedCorrupt: %v", err)
	}
	if !strings.Contains(err.Error(), runID) {
		t.Fatalf("错误必须包含 run ID %q: %v", runID, err)
	}
	if !strings.Contains(err.Error(), "line 2") {
		t.Fatalf("错误必须包含 1-based 物理行号 line 2: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("损坏 feed 不应返回部分前缀当完整结果: %+v", got)
	}
}

// TestReadFeedBadTailWithAndWithoutNewline 坏尾行（有/无结尾换行、唯一坏行、类型不匹配、空行后坏行）
// 一律报错并给出物理行号。
func TestReadFeedBadTailWithAndWithoutNewline(t *testing.T) {
	s, _ := openTestStore(t)
	valid := feedTestLine(t, feedTestMessage("m-1", 1, "尾行前合法消息"))
	cases := []struct {
		name     string
		raw      string
		wantLine string
	}{
		{name: "bad_tail_with_newline", raw: valid + "\n" + `{"id":"partial-tail"` + "\n", wantLine: "line 2"},
		{name: "bad_tail_without_newline", raw: valid + "\n" + `not-json-tail`, wantLine: "line 2"},
		{name: "only_bad_line", raw: `not-json-single` + "\n", wantLine: "line 1"},
		{name: "type_mismatch_tail", raw: valid + "\n" + `{"id":"m-2","seq":"not-a-number"}` + "\n", wantLine: "line 2"},
		{name: "bad_line_after_blank_lines", raw: valid + "\n\n\n" + `{"id":"bad-after-blanks"`, wantLine: "line 4"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runID := "run-feed-tail-" + tc.name
			writeRawFeedForTest(t, s, runID, tc.raw)
			got, err := s.ReadFeed(runID)
			if err == nil {
				t.Fatalf("%s: 坏尾行必须返回错误，不能静默返回前缀; got=%+v", tc.name, got)
			}
			if !errors.Is(err, ErrFeedCorrupt) {
				t.Fatalf("%s: 错误必须包装 ErrFeedCorrupt: %v", tc.name, err)
			}
			if !strings.Contains(err.Error(), runID) || !strings.Contains(err.Error(), tc.wantLine) {
				t.Fatalf("%s: 错误必须包含 run ID 与 %s: %v", tc.name, tc.wantLine, err)
			}
			if len(got) != 0 {
				t.Fatalf("%s: 损坏 feed 不得返回部分前缀: %+v", tc.name, got)
			}
		})
	}
}

// TestAppendFeedRefusesCorruptLog 损坏日志上 AppendFeed 必须报错且绝不向文件追加一个字节。
func TestAppendFeedRefusesCorruptLog(t *testing.T) {
	s, _ := openTestStore(t)
	runID := "run-feed-append-corrupt"
	raw := feedTestLine(t, feedTestMessage("m-1", 1, "合法")) + "\n" + `{"id":"broken"` + "\n"
	p := writeRawFeedForTest(t, s, runID, raw)
	before, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read before: %v", err)
	}

	saved, err := s.AppendFeed(runID, FeedMessage{ID: "m-append", Member: "user", Kind: "user-input", Body: "不得追加到损坏日志"})
	if err == nil {
		t.Fatalf("损坏日志上 AppendFeed 必须返回错误，不能静默续写: saved=%+v", saved)
	}
	if !errors.Is(err, ErrFeedCorrupt) {
		t.Fatalf("AppendFeed 错误必须包装 ErrFeedCorrupt: %v", err)
	}
	if !strings.Contains(err.Error(), runID) || !strings.Contains(err.Error(), "line 2") {
		t.Fatalf("AppendFeed 错误必须包含 run ID 与坏行行号: %v", err)
	}
	after, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read after: %v", err)
	}
	if !bytes.Equal(before, after) {
		t.Fatalf("损坏日志被追加/改写了:\n before=%q\n after=%q", before, after)
	}
}

// TestAppendFeedNormalSeqAndReadBack 正常日志追加语义不变：Seq 从 1 递增、ReadFeed 立即读回。
func TestAppendFeedNormalSeqAndReadBack(t *testing.T) {
	s, _ := openTestStore(t)
	runID := "run-feed-append-normal"
	first, err := s.AppendFeed(runID, FeedMessage{ID: "n-1", Member: "user", Kind: "user-input", Body: "第一条"})
	if err != nil {
		t.Fatalf("AppendFeed first: %v", err)
	}
	if first.Seq != 1 {
		t.Fatalf("首条 Seq 应为 1，实际 %d", first.Seq)
	}
	second, err := s.AppendFeed(runID, FeedMessage{ID: "n-2", Member: "system", Kind: "system", Body: "第二条"})
	if err != nil {
		t.Fatalf("AppendFeed second: %v", err)
	}
	if second.Seq != 2 {
		t.Fatalf("第二条 Seq 应为 2，实际 %d", second.Seq)
	}
	got, err := s.ReadFeed(runID)
	if err != nil || len(got) != 2 {
		t.Fatalf("正常追加后 ReadFeed: got=%v err=%v", got, err)
	}
	if got[0].ID != "n-1" || got[1].ID != "n-2" || got[1].Seq != 2 || got[1].Body != "第二条" {
		t.Fatalf("正常追加后消息内容错误: %+v", got)
	}
}

// TestReadFeedRejectsJSONNullAndEmptyObject JSON 合法但没有消息身份的行（null / {}）同样是坏消息，
// 不能当零值 FeedMessage 混进权威历史。
func TestReadFeedRejectsJSONNullAndEmptyObject(t *testing.T) {
	s, _ := openTestStore(t)
	valid := feedTestLine(t, feedTestMessage("m-1", 1, "合法消息"))
	cases := []struct {
		name     string
		raw      string
		wantLine string
	}{
		{name: "null_line", raw: valid + "\nnull\n", wantLine: "line 2"},
		{name: "empty_object", raw: valid + "\n{}\n", wantLine: "line 2"},
		{name: "null_first", raw: "null", wantLine: "line 1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runID := "run-feed-identity-" + tc.name
			writeRawFeedForTest(t, s, runID, tc.raw)
			got, err := s.ReadFeed(runID)
			if err == nil {
				t.Fatalf("%s: 无身份消息必须报错，不能返回零值消息: %+v", tc.name, got)
			}
			if !errors.Is(err, ErrFeedCorrupt) {
				t.Fatalf("%s: 错误必须包装 ErrFeedCorrupt: %v", tc.name, err)
			}
			if !strings.Contains(err.Error(), runID) || !strings.Contains(err.Error(), tc.wantLine) {
				t.Fatalf("%s: 错误必须含 run 与 %s: %v", tc.name, tc.wantLine, err)
			}
			if len(got) != 0 {
				t.Fatalf("%s: 损坏 feed 不得返回前缀: %+v", tc.name, got)
			}
		})
	}
}

// TestAppendFeedSeparatesLineWithoutTrailingNewline 合法尾行缺少结尾换行时，AppendFeed 必须先补换行，
// 否则新旧消息会粘成一行、下一次读取整份损坏。
func TestAppendFeedSeparatesLineWithoutTrailingNewline(t *testing.T) {
	s, _ := openTestStore(t)
	runID := "run-feed-append-no-trailing-newline"
	firstLine := feedTestLine(t, feedTestMessage("m-1", 1, "首条合法消息"))
	p := writeRawFeedForTest(t, s, runID, firstLine) // 故意不写结尾换行
	before, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	if len(before) == 0 || before[len(before)-1] == '\n' {
		t.Fatalf("夹具应以无结尾换行的合法行开始: %q", before)
	}

	second, err := s.AppendFeed(runID, FeedMessage{ID: "m-2", Member: "user", Kind: "user-input", Body: "第二条"})
	if err != nil {
		t.Fatalf("AppendFeed on newline-less valid tail: %v", err)
	}
	if second.Seq != 2 {
		t.Fatalf("第二条 Seq 应为 2，实际 %d", second.Seq)
	}
	got, err := s.ReadFeed(runID)
	if err != nil {
		t.Fatalf("补换行后 ReadFeed 应成功: %v", err)
	}
	if len(got) != 2 || got[0].ID != "m-1" || got[1].ID != "m-2" || got[1].Body != "第二条" {
		t.Fatalf("补换行后应读回两条完整消息: %+v", got)
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read after: %v", err)
	}
	lines := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("追加后应恰好两行（不得粘连），实际 %d 行: %q", len(lines), raw)
	}
}

// TestAppendFeedRejectsEmptyID 空 ID 消息写出后必然无法被 ReadFeed 读回，AppendFeed 必须当场拒绝。
func TestAppendFeedRejectsEmptyID(t *testing.T) {
	s, _ := openTestStore(t)
	runID := "run-feed-append-empty-id"
	if _, err := s.AppendFeed(runID, FeedMessage{Member: "user", Kind: "user-input", Body: "没有身份的消息"}); err == nil {
		t.Fatal("空 ID 消息不应被 AppendFeed 接受")
	}
	if got, err := s.ReadFeed(runID); err != nil || len(got) != 0 {
		t.Fatalf("被拒绝的空 ID 消息不应落盘: got=%+v err=%v", got, err)
	}
}
