package runtime

import (
	"os/exec"
	"sync"
)

// Child est un processus externe qui meurt avec go-loom, plantage compris (Job Object
// sous Windows, Pdeathsig sous Linux) : serveur modèle, sondes de calibration, moteurs
// média (DEP-02). Stop tue tout son arbre.
type Child struct {
	Cmd       *exec.Cmd
	AttachErr error // garde non posée : le processus survivrait à un plantage
	tree      *tree
	done      chan struct{}
	once      sync.Once
}

// Spawn démarre cmd ; after (facultatif) s'exécute à sa sortie, avant Done. Un
// rattachement au Job Object impossible n'empêche pas le démarrage (AttachErr).
func Spawn(cmd *exec.Cmd, after func()) (*Child, error) {
	sysAttr(cmd)
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	c := &Child{Cmd: cmd, done: make(chan struct{})}
	c.tree, c.AttachErr = attach(cmd.Process)
	go func() {
		cmd.Wait()
		if after != nil {
			after()
		}
		c.tree.close()
		close(c.done)
	}()
	return c, nil
}

// Done est fermé à la sortie du processus.
func (c *Child) Done() <-chan struct{} { return c.done }

// Alive : le processus tourne encore (false pour un Child nil).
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

// Stop tue l'arbre du processus et attend sa sortie ; false s'il était déjà mort.
func (c *Child) Stop() bool {
	if !c.Alive() {
		return false
	}
	c.once.Do(func() { c.tree.kill(c.Cmd.Process, c.done) })
	<-c.done
	return true
}
