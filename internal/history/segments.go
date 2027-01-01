package history

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	extension = ".jsonl"
	// header starts each file. An older bealerted must not misread newer files.
	header = `{"version":1}` + "\n"
	// segmentTime and segmentSize limit a file: files are removed one by one, and read whole.
	segmentTime = 24 * time.Hour
	segmentSize = 4 << 20

	defaultMaxSize = 1 << 30
	// memoryMaxSize is the default without a directory.
	memoryMaxSize = 16 << 20
)

// segments is a log of alerts in the order of their end, cut in files.
type segments struct {
	directory string
	maxSize   int64
	// size is the one of a segment.
	size int64

	// counting is held to read or to update the totals.
	counting sync.Mutex

	mu sync.Mutex
	// list has the oldest first.
	list []*segment
}

// segment is a file, or a part of the memory. The name of the file is its number, the time of
// its creation in milliseconds.
type segment struct {
	number int64
	size   int64
	last   time.Time // When it was written.
	data   []byte    // Without directory.
	totals *totals
}

// position is after the line of an alert. The ones before it are older.
type position struct{ segment, offset int64 }

func openSegments(options Options) (*segments, error) {
	l := &segments{directory: options.Directory, maxSize: options.MaxSize}
	if l.maxSize == 0 {
		l.maxSize = defaultMaxSize
		if l.directory == "" {
			l.maxSize = memoryMaxSize
		}
	}
	l.size = min(segmentSize, max(l.maxSize/8, 1))
	if l.directory == "" {
		return l, nil
	}
	if err := os.MkdirAll(l.directory, 0o700); err != nil {
		return nil, fmt.Errorf("history: %w", err)
	}
	entries, err := os.ReadDir(l.directory)
	if err != nil {
		return nil, fmt.Errorf("history: %w", err)
	}
	var numbers []int64
	for _, entry := range entries {
		number, err := strconv.ParseInt(strings.TrimSuffix(entry.Name(), extension), 10, 64)
		if err != nil || !strings.HasSuffix(entry.Name(), extension) {
			continue
		}
		numbers = append(numbers, number)
	}
	slices.Sort(numbers)
	for i, number := range numbers {
		one, err := l.open(number, i == len(numbers)-1)
		if err != nil {
			return nil, fmt.Errorf("history: %w", err)
		}
		if one != nil {
			l.list = append(l.list, one)
		}
	}
	return l, nil
}

func (l *segments) path(number int64) string {
	return filepath.Join(l.directory, strconv.FormatInt(number, 10)+extension)
}

// open checks a file. If it is the last one, the next write replaces what a crash left at its
// end.
func (l *segments) open(number int64, last bool) (*segment, error) {
	path := l.path(number)
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	content, err := readStart(path, len(header))
	if last && err == nil {
		content, err = os.ReadFile(path)
	}
	if err != nil {
		return nil, err
	}
	size := info.Size()
	if last {
		size = int64(bytes.LastIndexByte(content, '\n') + 1)
	}
	if size == 0 {
		return nil, os.Remove(path)
	}
	if !bytes.HasPrefix(content, []byte(header)) {
		return nil, fmt.Errorf("%s has a format that this version of bealerted cannot read, move it to start without its content", path)
	}
	return &segment{number: number, size: size, last: info.ModTime(), totals: &totals{}}, nil
}

func readStart(path string, size int) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	content, err := io.ReadAll(io.LimitReader(f, int64(size)))
	return content, errors.Join(err, f.Close())
}

// append writes alerts at the end, and returns how many are written.
func (l *segments) append(now time.Time, alerts []Alert) (int, error) {
	written := 0
	for written < len(alerts) {
		l.mu.Lock()
		var last *segment
		if len(l.list) > 0 {
			last = l.list[len(l.list)-1]
		}
		if last == nil || last.size >= l.size || now.UnixMilli()-last.number >= segmentTime.Milliseconds() {
			number := now.UnixMilli()
			if last != nil {
				number = max(number, last.number+1)
			}
			last = &segment{number: number, totals: &totals{}}
		}
		size := last.size
		l.mu.Unlock()

		var lines bytes.Buffer
		if size == 0 {
			lines.WriteString(header)
		}
		count := 0
		for _, a := range alerts[written:] {
			if count > 0 && size+int64(lines.Len()) >= l.size {
				break
			}
			line, err := json.Marshal(a)
			if err != nil {
				return written, err
			}
			lines.Write(line)
			lines.WriteByte('\n')
			count++
		}
		if l.directory != "" {
			if err := l.write(last.number, size, lines.Bytes()); err != nil {
				if size == 0 {
					_ = os.Remove(l.path(last.number)) // The next try has another file: this one would remain, and be read.
				}
				return written, fmt.Errorf("history: %w", err)
			}
		}
		l.mu.Lock()
		if l.directory == "" {
			last.data = append(last.data, lines.Bytes()...)
		}
		last.size, last.last = size+int64(lines.Len()), now
		if size == 0 {
			l.list = append(l.list, last)
		}
		l.mu.Unlock()
		written += count
	}
	return written, nil
}

// write adds lines after the known size, over what a failure may have left.
func (l *segments) write(number, size int64, lines []byte) error {
	f, err := os.OpenFile(l.path(number), os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if err = f.Truncate(size); err == nil {
		if _, err = f.WriteAt(lines, size); err == nil {
			err = f.Sync()
		}
	}
	return errors.Join(err, f.Close())
}

// clean removes the files written before a time, and the oldest ones if there are too many.
func (l *segments) clean(before time.Time) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	var total int64
	for _, one := range l.list {
		total += one.size
	}
	for len(l.list) > 0 {
		oldest := l.list[0]
		if !oldest.last.Before(before) && (total <= l.maxSize || len(l.list) == 1) {
			break
		}
		if l.directory != "" {
			if err := os.Remove(l.path(oldest.number)); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return fmt.Errorf("history: %w", err)
			}
		}
		total -= oldest.size
		l.list = l.list[1:]
	}
	return nil
}

// end is the position after the last alert.
func (l *segments) end() position { return position{math.MaxInt64, math.MaxInt64} }

// oldest returns when the first file was created, or the zero time.
func (l *segments) oldest() time.Time {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.list) == 0 {
		return time.Time{}
	}
	return time.UnixMilli(l.list[0].number).UTC()
}

// read gives the alerts before a position, the last one first, with the position after each,
// until the function returns false. It may stop at those that ended before a time.
func (l *segments) read(before position, from time.Time, use func(Alert, position) bool) error {
	l.mu.Lock()
	list := make([]segment, 0, len(l.list))
	for _, one := range l.list {
		if one.number <= before.segment {
			list = append(list, *one)
		}
	}
	l.mu.Unlock()
	for _, one := range slices.Backward(list) {
		if one.last.Before(from) {
			return nil
		}
		content := one.data
		if l.directory != "" {
			var err error
			content, err = os.ReadFile(l.path(one.number))
			if errors.Is(err, fs.ErrNotExist) {
				return nil // It was just removed, as those before it.
			}
			if err != nil {
				return fmt.Errorf("history: %w", err)
			}
		}
		end := min(one.size, int64(len(content)))
		if one.number == before.segment {
			end = min(end, before.offset)
		}
		for content = content[:max(end, 0)]; len(content) > len(header); {
			line := content[bytes.LastIndexByte(content[:len(content)-1], '\n')+1:]
			var a Alert
			// A line that a disk damaged does not hide the others.
			if json.Unmarshal(line, &a) == nil && !use(a, position{one.number, int64(len(content))}) {
				return nil
			}
			content = content[:len(content)-len(line)]
		}
	}
	return nil
}
