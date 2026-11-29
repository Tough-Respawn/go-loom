package delegate

import "sync"

// Cancels est le point de rendez-vous des annulations ciblées : la route HTTP demande,
// l'ouvrier observe entre deux événements et son run_shell pendant une commande
// longue (EXT-42 à EXT-44, `loom/tools/agent.py:46-103`). Aucun fil n'est tué.
type Cancels struct {
	mu     sync.Mutex
	active map[[2]string]*entry
}

type entry struct {
	ch   chan struct{}
	once sync.Once
}

func (w *entry) cancel() { w.once.Do(func() { close(w.ch) }) }

// Default est le registre du processus, partagé par la route et les ouvriers.
var Default = &Cancels{}

func (c *Cancels) register(sid, aid string) chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.active == nil {
		c.active = map[[2]string]*entry{}
	}
	w := &entry{ch: make(chan struct{})}
	c.active[[2]string{sid, aid}] = w
	return w.ch
}

func (c *Cancels) unregister(sid, aid string) {
	c.mu.Lock()
	delete(c.active, [2]string{sid, aid})
	c.mu.Unlock()
}

// Request demande l'arrêt d'un ouvrier : "cancelling" s'il est actif (idempotent),
// "unknown" s'il est inconnu ou terminé (WEB-27).
func (c *Cancels) Request(sid, aid string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	w := c.active[[2]string{sid, aid}]
	if w == nil {
		return "unknown"
	}
	w.cancel()
	return "cancelling"
}

// CancelSession annule tous les ouvriers actifs d'une session, jamais ceux des autres
// (EXT-43) ; rend leur nombre.
func (c *Cancels) CancelSession(sid string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for k, w := range c.active {
		if k[0] == sid {
			w.cancel()
			n++
		}
	}
	return n
}
