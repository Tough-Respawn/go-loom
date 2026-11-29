package runtime

import (
	"os/exec"
	"sync"
)

// Child est un moteur externe géré comme llama-server (DEP-02) : Job Object
// kill-on-close sous Windows, groupe et Pdeathsig sous Linux. Il meurt avec go-loom,
// et Stop tue tout son arbre.
type Child struct {
	cmd  *exec.Cmd
	tree *tree
	done chan struct{}
	once sync.Once
}

// StartChild démarre cmd sous la garde de processus de go-loom. Un rattachement au
// Job Object impossible n'empêche pas le démarrage (comme llama-server).
func StartChild(cmd *exec.Cmd) (*Child, error) {
	sysAttr(cmd)
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	t, _ := attach(cmd.Process)
	c := &Child{cmd: cmd, tree: t, done: make(chan struct{})}
	go func() {
		cmd.Wait()
		t.close()
		close(c.done)
	}()
	return c, nil
}

// Done est fermé à la sortie du processus.
func (c *Child) Done() <-chan struct{} { return c.done }

// Alive dit si le processus tourne encore.
func (c *Child) Alive() bool {
	if c == nil {
		return false
	}
	select {
	case <-c.done:
		return false
	default:
		return true
	}
}

// Stop tue l'arbre du processus et attend sa sortie ; sans effet s'il est déjà mort.
func (c *Child) Stop() {
	if !c.Alive() {
		return
	}
	c.once.Do(func() { c.tree.kill(c.cmd.Process, c.done) })
	<-c.done
}
