package guard

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
)

// Program is a guard of your own: one JSON event in, one JSON verdict out, a line
// each. It is started when first needed, and again after it fails.
type Program struct {
	// Start runs the program. stop must end it and be safe to call twice.
	Start func(ctx context.Context) (in io.Writer, out io.Reader, stop func(), err error)

	mu   sync.Mutex
	in   io.Writer
	out  *bufio.Reader
	stop func()
}

func (p *Program) Judge(ctx context.Context, e Event) (v Verdict, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return v, err
	}
	if p.stop == nil {
		in, out, stop, err := p.Start(ctx)
		if err != nil {
			return v, err
		}
		p.in, p.out, p.stop = in, bufio.NewReaderSize(out, 64<<10), stop
	}
	line, err := json.Marshal(e)
	if err != nil {
		return v, err
	}
	// After an error or a late answer, the next line might belong to another event.
	stop := p.stop
	quit := context.AfterFunc(ctx, stop)
	defer func() {
		if !quit() || err != nil {
			stop()
			p.stop = nil
		}
	}()
	if _, err = p.in.Write(append(line, '\n')); err != nil {
		return v, fmt.Errorf("the guard program ended: %w", err)
	}
	answer, more, err := p.out.ReadLine()
	if err != nil {
		return v, fmt.Errorf("the guard program ended: %w", err)
	}
	if more {
		err = errors.New("the guard program's answer is too long")
		return v, err
	}
	if err = json.Unmarshal(answer, &v); err != nil {
		return v, fmt.Errorf("the guard program did not answer with JSON: %s", clip(string(answer), 100))
	}
	return v, nil
}

// Close ends the program.
func (p *Program) Close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stop != nil {
		p.stop()
		p.stop = nil
	}
}
