// Faux llama-server compilé par le test : répond aux sondes --list-devices (aucun GPU)
// et --help, puis sert /health 200 sur --port jusqu'à être tué.
package main

import (
	"fmt"
	"net/http"
	"os"
	"slices"
)

func main() {
	args := os.Args[1:]
	if slices.Contains(args, "--list-devices") || slices.Contains(args, "--help") {
		return
	}
	port := ""
	if i := slices.Index(args, "--port"); i >= 0 && i+1 < len(args) {
		port = args[i+1]
	}
	http.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"status":"ok"}`) })
	fmt.Println(http.ListenAndServe("127.0.0.1:"+port, nil))
	os.Exit(1)
}
