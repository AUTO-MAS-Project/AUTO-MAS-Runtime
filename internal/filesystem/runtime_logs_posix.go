//go:build linux

package filesystem

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"
)

// NewRuntimeLogFiles 固定受管日志目录身份。
func NewRuntimeLogFiles(ctx context.Context, layout *config.Layout) (*RuntimeLogFiles, error) {
	if layout == nil {
		return nil, ErrInvalidArgument
	}
	c, err := managedPOSIX(ctx, layout, layout.RuntimeLogDir(), true)
	if err != nil {
		return nil, err
	}
	f := &RuntimeLogFiles{layout: layout, owner: &runtimeLogOwner{}}
	f.pins[0].chain = c
	return f, nil
}

// OpenAppend 打开当前首卷日志。
func (f *RuntimeLogFiles) OpenAppend(ctx context.Context, command string, date time.Time) (*RuntimeLogWriter, error) {
	return f.OpenAppendSegment(ctx, command, date, 0)
}

// OpenAppendSegment 追加已有卷或创建首个卷。
func (f *RuntimeLogFiles) OpenAppendSegment(ctx context.Context, command string, date time.Time, sequence uint64) (*RuntimeLogWriter, error) {
	return f.openSegment(ctx, command, date, sequence, false)
}

// CreateSegment 独占创建新的日志卷。
func (f *RuntimeLogFiles) CreateSegment(ctx context.Context, command string, date time.Time, sequence uint64) (*RuntimeLogWriter, error) {
	return f.openSegment(ctx, command, date, sequence, true)
}
func (f *RuntimeLogFiles) openSegment(ctx context.Context, command string, date time.Time, sequence uint64, exclusive bool) (*RuntimeLogWriter, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return nil, ErrClosed
	}
	path, err := f.layout.RuntimeLogSegmentFile(command, date, sequence)
	if err != nil {
		return nil, err
	}
	if err = f.pins[0].chain.verify(ctx); err != nil {
		return nil, err
	}
	c, err := managedPOSIX(ctx, f.layout, f.layout.RuntimeLogDir(), false)
	if err != nil {
		return nil, err
	}
	flags := unix.O_WRONLY | unix.O_APPEND | unix.O_CREAT
	if exclusive {
		flags |= unix.O_EXCL
	}
	file, err := openPOSIXFile(c, filepath.Base(path), flags)
	if err != nil {
		return nil, errors.Join(err, c.close())
	}
	w := &RuntimeLogWriter{path: path, file: pinnedObject{file: file}}
	w.pins[0].chain = c
	return w, nil
}

// Write 追加一条完整记录，容量不足时拒绝整条记录。
func (w *RuntimeLogWriter) Write(data []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return 0, ErrClosed
	}
	if err := w.pins[0].chain.verify(context.Background()); err != nil {
		return 0, err
	}
	stat, err := w.file.file.Stat()
	if err != nil {
		return 0, err
	}
	if stat.Size()+int64(len(data)) > MaxRuntimeLogBytes {
		return 0, ErrRuntimeLogCapacity
	}
	return w.file.file.Write(data)
}

// Path 返回日志诊断路径。
func (w *RuntimeLogWriter) Path() string { return w.path }

// Close 幂等释放写入句柄。
func (w *RuntimeLogWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.closed {
		w.closed = true
		w.closeErr = errors.Join(w.file.file.Close(), w.pins[0].chain.close())
	}
	return w.closeErr
}

// List 返回已检查的普通日志文件身份令牌。
func (f *RuntimeLogFiles) List(ctx context.Context) ([]RuntimeLogFile, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return nil, ErrClosed
	}
	c := f.pins[0].chain
	if err := c.verify(ctx); err != nil {
		return nil, err
	}
	fd, err := unix.Openat(int(c.leaf().Fd()), ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	directory := os.NewFile(uintptr(fd), f.layout.RuntimeLogDir())
	names, err := directory.Readdirnames(-1)
	err = errors.Join(err, directory.Close())
	if err != nil {
		return nil, err
	}
	result := make([]RuntimeLogFile, 0, len(names))
	for _, name := range names {
		file, err := openPOSIXFile(c, name, unix.O_RDONLY)
		if err != nil {
			return nil, err
		}
		var st unix.Stat_t
		err = unix.Fstat(int(file.Fd()), &st)
		if err != nil {
			return nil, errors.Join(err, file.Close())
		}
		digest, err := runtimeLogSampleDigest(ctx, file, st.Size)
		err = errors.Join(err, file.Close())
		if err != nil {
			return nil, err
		}
		id := posixIdentityFromStat(&st)
		result = append(result, RuntimeLogFile{
			owner:                 f.owner,
			path:                  filepath.Join(f.layout.RuntimeLogDir(), name),
			name:                  name,
			volumeSerial:          id.directory.volumeSerial,
			fileID:                id.directory.fileID,
			changeTimeSeconds:     id.changeTimeSeconds,
			changeTimeNanoseconds: id.changeTimeNanoseconds,
			generation:            id.generation,
			size:                  st.Size,
			contentDigest:         digest,
		})
	}
	return result, nil
}

// Remove 仅消费本目录生成且身份与内容均未改变的日志令牌。
func (f *RuntimeLogFiles) Remove(ctx context.Context, token RuntimeLogFile) (RemoveResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return RemoveResult{}, ErrClosed
	}
	if token.owner != f.owner || token.owner == nil || token.name != filepath.Base(token.name) {
		return RemoveResult{}, ErrInvalidToken
	}
	c := f.pins[0].chain
	if err := c.verify(ctx); err != nil {
		return RemoveResult{}, err
	}
	file, err := openPOSIXFile(c, token.name, unix.O_RDONLY)
	if err != nil {
		if errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ELOOP) || errors.Is(err, ErrUnsafeHardLink) {
			return RemoveResult{}, ErrIdentityChanged
		}
		return RemoveResult{}, err
	}
	result, err := f.removePOSIXLog(ctx, token, file)
	return result, errors.Join(err, file.Close())
}

func (f *RuntimeLogFiles) removePOSIXLog(ctx context.Context, token RuntimeLogFile, file *os.File) (RemoveResult, error) {
	var before unix.Stat_t
	if err := unix.Fstat(int(file.Fd()), &before); err != nil {
		return RemoveResult{}, err
	}
	id := posixIdentityFromStat(&before)
	if id.directory.volumeSerial != token.volumeSerial ||
		id.directory.fileID != token.fileID ||
		id.directory.attributes&unix.S_IFMT != unix.S_IFREG ||
		id.directory.numberOfLinks != 1 ||
		id.changeTimeSeconds != token.changeTimeSeconds ||
		id.changeTimeNanoseconds != token.changeTimeNanoseconds ||
		id.generation != token.generation ||
		before.Size != token.size {
		return RemoveResult{}, ErrIdentityChanged
	}
	digest, err := runtimeLogSampleDigest(ctx, file, before.Size)
	if err != nil {
		return RemoveResult{}, err
	}
	if digest != token.contentDigest {
		return RemoveResult{}, ErrIdentityChanged
	}
	c := f.pins[0].chain
	if err := c.verify(ctx); err != nil {
		return RemoveResult{}, err
	}
	var current unix.Stat_t
	err = unix.Fstatat(int(c.leaf().Fd()), token.name, &current, unix.AT_SYMLINK_NOFOLLOW)
	if errors.Is(err, unix.ENOENT) {
		return RemoveResult{}, ErrIdentityChanged
	}
	if err != nil {
		return RemoveResult{}, err
	}
	if posixIdentityFromStat(&current) != id {
		return RemoveResult{}, ErrIdentityChanged
	}
	err = unix.Unlinkat(int(c.leaf().Fd()), token.name, 0)
	return RemoveResult{MutationApplied: err == nil}, err
}

const runtimeLogSampleBytes = 4096

// runtimeLogSampleDigest 对日志文件首尾各最多 4 KiB 计算 O(1) 指纹，
// 既能在 Linux 粗粒度时间戳下识别同 inode 覆盖，又避免枚举时全量读取大日志，
// 且允许超过 MaxRuntimeLogBytes 的遗留日志继续被保留策略清理。
// 采样期间若文件被截断导致短读，立即返回 ErrIdentityChanged 拒绝签发或消费令牌。
func runtimeLogSampleDigest(ctx context.Context, file *os.File, size int64) ([32]byte, error) {
	var digest [32]byte
	if err := ctx.Err(); err != nil {
		return digest, err
	}
	hash := sha256.New()
	if size <= 0 {
		copy(digest[:], hash.Sum(nil))
		return digest, nil
	}
	var headBuf [runtimeLogSampleBytes]byte
	headLen := min(size, int64(len(headBuf)))
	n, err := io.ReadFull(io.NewSectionReader(file, 0, headLen), headBuf[:headLen])
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return digest, ErrIdentityChanged
	}
	if err != nil {
		return digest, err
	}
	_, _ = hash.Write(headBuf[:n])
	if size > int64(len(headBuf)) {
		var tailBuf [runtimeLogSampleBytes]byte
		tailLen := min(size-int64(len(headBuf)), int64(len(tailBuf)))
		tailOffset := size - tailLen
		n, err = io.ReadFull(io.NewSectionReader(file, tailOffset, tailLen), tailBuf[:tailLen])
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return digest, ErrIdentityChanged
		}
		if err != nil {
			return digest, err
		}
		_, _ = hash.Write(tailBuf[:n])
	}
	if err := ctx.Err(); err != nil {
		return digest, err
	}
	copy(digest[:], hash.Sum(nil))
	return digest, nil
}

// Close 幂等关闭日志目录能力。
func (f *RuntimeLogFiles) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.closed {
		f.closed = true
		f.closeErr = f.pins[0].chain.close()
	}
	return f.closeErr
}
