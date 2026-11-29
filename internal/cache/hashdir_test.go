package cache

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

type linkKind struct {
	name string
	dir  func(t *testing.T, link, target string)
	file func(t *testing.T, link, target string) // nil ならファイルへのリンクを作らない
}

// linkKinds は、HashDir のテストで作るリンクの種類です。Windows のジャンクションはディレクトリにしか
// 張れず、シンボリックリンクは Windows では権限が要ります(作れなければ飛ばす)。
var linkKinds = []linkKind{
	{"junction", junction, nil},
	{"symlink", symlink, symlink},
}

func junction(t *testing.T, link, target string) {
	t.Helper()
	if runtime.GOOS != "windows" {
		t.Skip("ジャンクションは Windows にしかありません")
	}
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput(); err != nil {
		t.Fatalf("ジャンクションを作れません: %v\n%s", err, out)
	}
}

func symlink(t *testing.T, link, target string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("シンボリックリンクを作れません(権限が要る): %v", err)
		}
		t.Fatal(err)
	}
}

// linkTree は root の下に次の形を作り、testdata のパスを返します。dangling なら、たどれないリンクも置きます。
//
//	root/out/o.txt                 testdata の外のディレクトリのファイル
//	root/file.txt                  testdata の外のファイル
//	root/td/real/f.txt
//	root/td/in    -> root/td/real  testdata の中のディレクトリ
//	root/td/out   -> root/out      testdata の外のディレクトリ
//	root/td/loop  -> root/td       祖先(ループ)
//	root/td/real/back -> root/td   祖先(ループ。2 本あると、ループを切らなければ指数的に増える)
//	root/td/f.txt -> root/file.txt  ファイル(作れる種類だけ)
//	root/td/dead  -> root/nowhere  たどれない(dangling のときだけ)
func linkTree(t *testing.T, k linkKind, root string, dangling bool) string {
	t.Helper()
	td := filepath.Join(root, "td")
	writeFile(t, filepath.Join(root, "out", "o.txt"), "1")
	writeFile(t, filepath.Join(root, "file.txt"), "1")
	writeFile(t, filepath.Join(td, "real", "f.txt"), "1")
	k.dir(t, filepath.Join(td, "in"), filepath.Join(td, "real"))
	k.dir(t, filepath.Join(td, "out"), filepath.Join(root, "out"))
	k.dir(t, filepath.Join(td, "loop"), td)
	k.dir(t, filepath.Join(td, "real", "back"), td)
	if k.file != nil {
		k.file(t, filepath.Join(td, "f.txt"), filepath.Join(root, "file.txt"))
	}
	if dangling {
		k.dir(t, filepath.Join(td, "dead"), filepath.Join(root, "nowhere"))
	}
	return td
}

// TestHashDirLinks は、testdata の中のリンク(ジャンクションとシンボリックリンク)で HashDir が止まらず、
// リンク先(testdata の外を含む)の変更でハッシュが変わることを確かめます。ループは切り、たどれないリンクは
// リンクとして記録します。たどったリンクの行き先のパスはハッシュに入れないので、同じ形の木なら
// 置き場所が違っても同じハッシュになります。
func TestHashDirLinks(t *testing.T) {
	for _, k := range linkKinds {
		t.Run(k.name, func(t *testing.T) {
			root := t.TempDir()
			td := linkTree(t, k, root, true)
			before, err := HashDir(td)
			if err != nil {
				t.Fatalf("HashDir: %v", err)
			}
			changes := []string{filepath.Join("out", "o.txt")}
			if k.file != nil {
				changes = append(changes, "file.txt")
			}
			for _, f := range changes {
				writeFile(t, filepath.Join(root, f), "2")
				after, err := HashDir(td)
				if err != nil {
					t.Fatalf("HashDir: %v", err)
				}
				if after == before {
					t.Errorf("testdata の外のリンク先 %s を変えても、ハッシュが変わらない", f)
				}
				before = after
			}

			// たどれないリンクの行き先は記録するので、置き場所によらないことは、それを除いた木で比べる。
			a, err := HashDir(linkTree(t, k, t.TempDir(), false))
			if err != nil {
				t.Fatalf("HashDir: %v", err)
			}
			b, err := HashDir(linkTree(t, k, t.TempDir(), false))
			if err != nil {
				t.Fatalf("HashDir: %v", err)
			}
			if a != b {
				t.Error("同じ形の木なのに、置き場所でハッシュが変わる")
			}
		})
	}
}

// TestHashDirNestedLinks は、入れ子のディレクトリのそれぞれに自分を指すリンクがあっても、ループを
// すぐに切ることを確かめます。普通のディレクトリを祖先に入れないと、リンクを 1 周してから切るので、
// たどる量が深さの指数で増えます(深さ 16 で約 13 万個のディレクトリを読み、数分かかる)。
func TestHashDirNestedLinks(t *testing.T) {
	for _, k := range linkKinds {
		t.Run(k.name, func(t *testing.T) {
			td := filepath.Join(t.TempDir(), "td")
			d := td
			for i := range 16 {
				d = filepath.Join(d, fmt.Sprint("d", i))
				writeFile(t, filepath.Join(d, "f.txt"), fmt.Sprint(i))
				k.dir(t, filepath.Join(d, "self"), d)
			}
			if _, err := HashDir(td); err != nil {
				t.Fatalf("HashDir: %v", err)
			}
		})
	}
}
