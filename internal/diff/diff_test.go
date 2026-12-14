package diff

import (
	"strings"
	"testing"
)

func TestDiffUnchanged(t *testing.T) {
	if got := Lines("a\nb", "a\nb"); got != "" {
		t.Errorf("expected empty diff, got %q", got)
	}
}

func TestDiffReplace(t *testing.T) {
	got := Lines("Книга\nЧёрный чай.\nНе дарить сладкое.", "Книга\nЗелёный чай.\nНастольная игра.\nНе дарить сладкое.")
	for _, want := range []string{"- Чёрный чай.", "+ Зелёный чай.", "+ Настольная игра.", "  Не дарить сладкое."} {
		if !strings.Contains(got, want) {
			t.Errorf("diff missing %q in:\n%s", want, got)
		}
	}
}

func TestDiffSingleLine(t *testing.T) {
	got := Lines("старое", "новое")
	if !strings.Contains(got, "- старое") || !strings.Contains(got, "+ новое") {
		t.Errorf("single-line diff = %q", got)
	}
}

func TestDiffAdditionAndDeletion(t *testing.T) {
	got := Lines("Книга", "Книга\nЧай")
	if !strings.Contains(got, "+ Чай") || !strings.Contains(got, "  Книга") {
		t.Errorf("addition diff = %q", got)
	}
	got = Lines("Книга\nЧай", "Книга")
	if !strings.Contains(got, "- Чай") {
		t.Errorf("deletion diff = %q", got)
	}
}

func TestDiffUnicode(t *testing.T) {
	got := Lines("Яблоко 🍎\nГруша", "Яблоко 🍏\nГруша")
	if !strings.Contains(got, "- Яблоко 🍎") || !strings.Contains(got, "+ Яблоко 🍏") {
		t.Errorf("unicode diff = %q", got)
	}
}

func TestDiffBoundedContext(t *testing.T) {
	// 20 unchanged lines, one change in the middle: context must be bounded.
	var oldLines, newLines []string
	for i := 0; i < 10; i++ {
		oldLines = append(oldLines, fmtS(i))
		newLines = append(newLines, fmtS(i))
	}
	oldLines = append(oldLines, "старая")
	newLines = append(newLines, "новая")
	for i := 10; i < 20; i++ {
		oldLines = append(oldLines, fmtS(i))
		newLines = append(newLines, fmtS(i))
	}
	got := Lines(strings.Join(oldLines, "\n"), strings.Join(newLines, "\n"))
	if strings.Contains(got, "  0\n") || strings.Contains(got, "  19") {
		t.Errorf("context not bounded:\n%s", got)
	}
	if !strings.Contains(got, "- старая") || !strings.Contains(got, "+ новая") {
		t.Errorf("change missing:\n%s", got)
	}
}

func TestSplitChunks(t *testing.T) {
	long := strings.Repeat("+ строка\n", 1000)
	chunks := SplitChunks(long, 2000)
	if len(chunks) < 2 {
		t.Fatalf("expected chunks, got %d", len(chunks))
	}
	total := 0
	for _, c := range chunks {
		if len([]rune(c)) > 2000 {
			t.Errorf("chunk too long: %d", len([]rune(c)))
		}
		total += strings.Count(c, "+ строка")
	}
	if total != 1000 {
		t.Errorf("content lost: %d", total)
	}
}

func fmtS(i int) string {
	return "строка " + string(rune('a'+i%26))
}
