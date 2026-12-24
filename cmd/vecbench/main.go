// Command vecbench measures the vector index against exact search: recall@10 and
// the latency of a query, for several search widths and with filters.
//
//	vecbench                                         clustered random vectors
//	vecbench -base sift_base.fvecs -query sift_query.fvecs
//
// The files are in the format of http://corpus-texmex.irisa.fr/. The results in
// docs/VECTOR.md come from this program.
package main

import (
	"bufio"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/Youssef-joe/SoldierDB/engine/db"
	"github.com/Youssef-joe/SoldierDB/engine/sql"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "vecbench:", err)
		os.Exit(1)
	}
}

func run() error {
	base := flag.String("base", "", "fvecs file with the vectors to store")
	query := flag.String("query", "", "fvecs file with the vectors to search for")
	n := flag.Int("n", 10000, "how many vectors to store")
	queries := flag.Int("queries", 100, "how many queries to run")
	dim := flag.Int("dim", 128, "dimensions of the random vectors")
	m := flag.Int("m", 16, "links per node")
	efc := flag.Int("ef-construction", 100, "search width while building")
	flag.Parse()

	var stored, asked [][]float32
	var err error
	what := "clustered random vectors"
	if *base != "" {
		what = filepath.Base(*base)
		if stored, err = readVectors(*base, *n); err != nil {
			return err
		}
		if asked, err = readVectors(*query, *queries); err != nil {
			return err
		}
	} else {
		all := randomVectors(*n+*queries, *dim)
		stored, asked = all[:*n], all[*n:]
	}
	if len(stored) == 0 || len(asked) == 0 || len(stored[0]) != len(asked[0]) {
		return errors.New("the files are empty or have different dimensions")
	}

	dir, err := os.MkdirTemp("", "vecbench")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	e, err := sql.OpenWithOptions(filepath.Join(dir, "v.db"), db.Options{NoSync: true})
	if err != nil {
		return err
	}
	defer e.Close()

	if _, err := e.Exec(fmt.Sprintf(`CREATE TABLE v (id INTEGER PRIMARY KEY, one INTEGER, ten INTEGER, half INTEGER, e VECTOR(%d)); BEGIN`, len(stored[0]))); err != nil {
		return err
	}
	insert, err := e.Prepare(`INSERT INTO v VALUES (?, ?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	rng := rand.New(rand.NewSource(2))
	for i, vec := range stored {
		// Columns to filter by that have nothing to do with the vector.
		if _, err := insert.Exec(i, rng.Intn(100), rng.Intn(10), rng.Intn(2), vec); err != nil {
			return err
		}
	}
	if _, err := e.Exec(`COMMIT; CREATE INDEX v_one ON v (one); CREATE INDEX v_ten ON v (ten); CREATE INDEX v_half ON v (half)`); err != nil {
		return err
	}
	start := time.Now()
	if _, err := e.Exec(fmt.Sprintf(`CREATE INDEX v_e ON v USING hnsw (e) WITH (m = %d, ef_construction = %d)`, *m, *efc)); err != nil {
		return err
	}
	fmt.Printf("%s: %d vectors, %d dimensions, %d queries, m = %d, ef_construction = %d, built in %.1f s\n\n",
		what, len(stored), len(stored[0]), len(asked), *m, *efc, time.Since(start).Seconds())

	fmt.Println("| Search | recall@10 | p50 | p99 | pages read |")
	fmt.Println("| --- | ---: | ---: | ---: | ---: |")
	truth, err := measure(e, "exact", "", true, asked, nil)
	if err != nil {
		return err
	}
	for _, ef := range []int{10, 20, 40, 64, 100, 200, 400} {
		if _, err := e.Exec(fmt.Sprintf("PRAGMA hnsw_ef_search = %d", ef)); err != nil {
			return err
		}
		if _, err := measure(e, fmt.Sprintf("hnsw, ef_search = %d", ef), "", false, asked, truth); err != nil {
			return err
		}
	}
	if _, err := e.Exec("PRAGMA hnsw_ef_search = 64"); err != nil {
		return err
	}

	fmt.Println("\n| Filter, ef_search = 64 | recall@10 | p50 | p99 | pages read |")
	fmt.Println("| --- | ---: | ---: | ---: | ---: |")
	for _, f := range []struct{ name, where string }{
		{"1% of the rows, indexed", "WHERE one = 7"},
		{"1% of the rows, no index", "WHERE one + 0 = 7"},
		{"10% of the rows, indexed", "WHERE ten = 7"},
		{"10% of the rows, no index", "WHERE ten + 0 = 7"},
		{"50% of the rows, indexed", "WHERE half = 1"},
	} {
		truth, err := measure(e, f.name+", exact", f.where, true, asked, nil)
		if err != nil {
			return err
		}
		if _, err := measure(e, f.name, f.where, false, asked, truth); err != nil {
			return err
		}
	}
	return nil
}

// measure runs all queries and prints a line of the table. It returns the
// distances of the rows it found. A row counts as a true neighbour if it is as
// close as the last one of the exact result: which of several rows with the same
// distance are returned is arbitrary.
func measure(e *sql.Engine, name, where string, exact bool, queries [][]float32, truth [][]float64) ([][]float64, error) {
	order := "EUCLIDEAN_DISTANCE(e, ?)"
	if exact {
		order += " + 0" // no longer the form that the planner uses the index for
	}
	stmt, err := e.Prepare(`SELECT EUCLIDEAN_DISTANCE(e, ?) FROM v ` + where + ` ORDER BY ` + order + ` LIMIT 10`)
	if err != nil {
		return nil, err
	}
	var times []time.Duration
	var pages int64
	found, total := 0, 0
	distances := make([][]float64, len(queries))
	for i, q := range queries {
		start := time.Now()
		res, err := stmt.Exec(q, q)
		if err != nil {
			return nil, err
		}
		times = append(times, time.Since(start))
		pages += res.PagesRead
		for _, row := range res.Rows {
			distances[i] = append(distances[i], row[0].Real)
		}
		if truth != nil {
			total += len(truth[i])
			for _, d := range distances[i] {
				if d <= truth[i][len(truth[i])-1] {
					found++
				}
			}
		}
	}
	slices.Sort(times)
	recall := 1.0
	if total > 0 {
		recall = float64(found) / float64(total)
	}
	at := func(p float64) string {
		return fmt.Sprintf("%.2f ms", float64(times[int(p*float64(len(times)-1))].Microseconds())/1000)
	}
	fmt.Printf("| %s | %.3f | %s | %s | %d |\n", name, recall, at(0.5), at(0.99), pages/int64(len(queries)))
	return distances, nil
}

// readVectors reads up to limit vectors: each is its dimension as int32, followed
// by the components as float32, all little-endian.
func readVectors(path string, limit int) ([][]float32, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	r := bufio.NewReader(f)
	var list [][]float32
	for len(list) < limit {
		var dim int32
		if err := binary.Read(r, binary.LittleEndian, &dim); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return nil, err
		}
		if dim < 1 || dim > 1<<16 || !strings.HasSuffix(path, ".fvecs") {
			return nil, fmt.Errorf("%s is not an fvecs file", path)
		}
		vec := make([]float32, dim)
		if err := binary.Read(r, binary.LittleEndian, vec); err != nil {
			return nil, err
		}
		list = append(list, vec)
	}
	return list, nil
}

// randomVectors returns vectors in clusters of different sizes and densities.
// Uniform noise would be harder than any real data: all distances are alike.
func randomVectors(n, dim int) [][]float32 {
	rng := rand.New(rand.NewSource(1))
	centers := make([][]float64, max(10, n/200))
	for i := range centers {
		centers[i] = make([]float64, dim)
		for j := range centers[i] {
			centers[i][j] = rng.NormFloat64()
		}
	}
	list := make([][]float32, n)
	for i := range list {
		c := int(math.Pow(rng.Float64(), 2) * float64(len(centers)))
		spread := 0.2 + 0.6*float64(c%7)/7
		list[i] = make([]float32, dim)
		for j := range list[i] {
			list[i][j] = float32(centers[c][j] + spread*rng.NormFloat64())
		}
	}
	return list
}
