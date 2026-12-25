//go:build windows

package workbench

import (
	"io"
	"os"

	"golang.org/x/sys/windows"
)

// readFileForSessions 在 Windows 以 FILE_SHARE_READ|FILE_SHARE_WRITE|FILE_SHARE_DELETE 只读打开目标文件。
// Go 的 os.Open/os.ReadFile 默认不共享删除（FILE_SHARE_DELETE），读取句柄会让 Engine 的原子替换
// （os.Rename）在 Windows 上偶发失败并干扰正在运行的 Engine；共享删除保证 sessions 只读列表不阻塞
// Engine 落盘，也不持有任何写权限。返回的错误保留 os.ErrNotExist 语义（由调用方决定跳过还是报错）。
func readFileForSessions(path string) ([]byte, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	h, err := windows.CreateFile(
		name,
		windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_ATTRIBUTE_NORMAL,
		0,
	)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	f := os.NewFile(uintptr(h), path)
	if f == nil {
		_ = windows.CloseHandle(h)
		return nil, &os.PathError{Op: "open", Path: path, Err: os.ErrInvalid}
	}
	defer f.Close()
	raw, rerr := io.ReadAll(f)
	if rerr != nil {
		return nil, &os.PathError{Op: "read", Path: path, Err: rerr}
	}
	return raw, nil
}
