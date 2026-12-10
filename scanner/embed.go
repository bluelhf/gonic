//go:build embed

package scanner

import (
	"encoding/binary"
	"fmt"
	"log"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	ort "github.com/yalue/onnxruntime_go"

	"go.senan.xyz/gonic/db"
)

type embedState struct {
	embedModelPath string
	embedMu        sync.Mutex
	embedRunning   bool
	embedPending   bool
}

func (s *Scanner) SetEmbedConfig(modelPath string) {
	s.embedModelPath = strings.TrimSpace(modelPath)
}

// onnxruntime_go defaults to dlopening "onnxruntime.so"; we honor the python
// convention for pointing at the library, otherwise the loader does its thing
func (s *Scanner) initONNXRuntime() error {
	if p := strings.TrimSpace(os.Getenv("ONNXRUNTIME_LIBRARY_PATH")); p != "" {
		ort.SetSharedLibraryPath(p)
	}
	return ort.InitializeEnvironment()
}

func (s *Scanner) triggerEmbed() {
	if s.embedModelPath == "" {
		return
	}
	s.embedMu.Lock()
	if s.embedRunning {
		s.embedPending = true
		s.embedMu.Unlock()
		return
	}
	s.embedRunning = true
	s.embedMu.Unlock()

	go func() {
		for {
			s.runEmbedPending()

			s.embedMu.Lock()
			if s.embedPending {
				s.embedPending = false
				s.embedMu.Unlock()
				continue
			}
			s.embedRunning = false
			s.embedMu.Unlock()
			return
		}
	}()
}

const (
	embedSampleRate = 16000
	embedNFFT       = 512
	embedHop        = 256
	embedNFreqs     = embedNFFT/2 + 1
	embedNMels      = 96
	embedPatchLen   = 128
	embedMaxPatches = 40
)

var (
	ortInitOnce sync.Once
	ortInitErr  error
)

// fft512 computes an in-place 512-point radix-2 Cooley-Tukey FFT.
func fft512(re, im *[embedNFFT]float64) {
	// Bit-reversal permutation
	for i, j := 1, 0; i < embedNFFT; i++ {
		bit := embedNFFT >> 1
		for ; j&bit != 0; bit >>= 1 {
			j ^= bit
		}
		j ^= bit
		if i < j {
			re[i], re[j] = re[j], re[i]
			im[i], im[j] = im[j], im[i]
		}
	}
	for size := 2; size <= embedNFFT; size <<= 1 {
		half := size >> 1
		ang := -2.0 * math.Pi / float64(size)
		wStepRe, wStepIm := math.Cos(ang), math.Sin(ang)
		for start := 0; start < embedNFFT; start += size {
			wRe, wIm := 1.0, 0.0
			for k := range half {
				i1 := start + k
				i2 := i1 + half
				tRe := wRe*re[i2] - wIm*im[i2]
				tIm := wRe*im[i2] + wIm*re[i2]
				re[i2] = re[i1] - tRe
				im[i2] = im[i1] - tIm
				re[i1] += tRe
				im[i1] += tIm
				wRe, wIm = wRe*wStepRe-wIm*wStepIm, wRe*wStepIm+wIm*wStepRe
			}
		}
	}
}

func computeLogMel(samples []float32) []float32 {
	var hannWin [embedNFFT]float64
	for i := range embedNFFT {
		hannWin[i] = 0.5 * (1.0 - math.Cos(2.0*math.Pi*float64(i)/float64(embedNFFT)))
	}

	hzToMel := func(hz float64) float64 { return 2595.0 * math.Log10(1.0+hz/700.0) }
	melToHz := func(m float64) float64 { return 700.0 * (math.Pow(10.0, m/2595.0) - 1.0) }

	var fftFreqs [embedNFreqs]float64
	for i := range embedNFreqs {
		fftFreqs[i] = float64(i) * (float64(embedSampleRate) / 2.0) / float64(embedNFreqs-1)
	}
	melMin := hzToMel(0.0)
	melMax := hzToMel(float64(embedSampleRate) / 2.0)
	var hzPts [embedNMels + 2]float64
	for i := range embedNMels + 2 {
		m := melMin + (melMax-melMin)*float64(i)/float64(embedNMels+1)
		hzPts[i] = melToHz(m)
	}
	var melFB [embedNMels][embedNFreqs]float64
	for i := range embedNMels {
		enorm := 2.0 / math.Max(hzPts[i+2]-hzPts[i], 1e-12)
		for k := range embedNFreqs {
			lower := (fftFreqs[k] - hzPts[i]) / math.Max(hzPts[i+1]-hzPts[i], 1e-12)
			upper := (hzPts[i+2] - fftFreqs[k]) / math.Max(hzPts[i+2]-hzPts[i+1], 1e-12)
			v := math.Max(0.0, math.Min(lower, upper))
			melFB[i][k] = v * enorm
		}
	}

	// Center-padded STFT frames (n_fft=512, hop=256)
	pad := embedNFFT / 2
	nFrames := 1 + len(samples)/embedHop
	out := make([]float32, nFrames*embedNMels)

	var re, im [embedNFFT]float64
	var power [embedNFreqs]float64

	for f := range nFrames {
		center := f * embedHop
		start := center - pad
		for i := range embedNFFT {
			idx := start + i
			if idx >= 0 && idx < len(samples) {
				re[i] = float64(samples[idx]) * hannWin[i]
			} else {
				re[i] = 0
			}
			im[i] = 0
		}
		fft512(&re, &im)
		for k := range embedNFreqs {
			power[k] = re[k]*re[k] + im[k]*im[k]
		}
		rowOff := f * embedNMels
		for m := range embedNMels {
			var sum float64
			fb := &melFB[m]
			for k := range embedNFreqs {
				sum += fb[k] * power[k]
			}
			out[rowOff+m] = float32(math.Log10(1.0 + 10000.0*sum))
		}
	}
	return out
}

func decodeAudioMono16k(absPath string) ([]float32, error) {
	cmd := exec.Command("ffmpeg", "-v", "error", "-i", absPath, "-ac", "1", "-ar", "16000", "-f", "f32le", "-")
	raw, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("ffmpeg decode: %w", err)
	}
	n := len(raw) / 4
	if n == 0 {
		return nil, fmt.Errorf("empty audio: %s", absPath)
	}
	samples := make([]float32, n)
	for i := range n {
		samples[i] = math.Float32frombits(binary.LittleEndian.Uint32(raw[i*4 : i*4+4]))
	}
	return samples, nil
}

func embedTrackWithSession(sess *ort.DynamicAdvancedSession, absPath string) ([]float32, error) {
	samples, err := decodeAudioMono16k(absPath)
	if err != nil {
		return nil, err
	}
	logMel := computeLogMel(samples)
	nFrames := len(logMel) / embedNMels

	var patchData []float32
	var nPatches int
	if nFrames < embedPatchLen {
		nPatches = 1
		patchData = make([]float32, embedPatchLen*embedNMels)
		copy(patchData, logMel)
	} else {
		var starts []int
		for s := 0; s <= nFrames-embedPatchLen; s += 64 {
			starts = append(starts, s)
		}
		if len(starts) > embedMaxPatches {
			selected := make([]int, embedMaxPatches)
			for i := range embedMaxPatches {
				idx := i * (len(starts) - 1) / (embedMaxPatches - 1)
				selected[i] = starts[idx]
			}
			starts = selected
		}
		nPatches = len(starts)
		patchData = make([]float32, nPatches*embedPatchLen*embedNMels)
		stride := embedPatchLen * embedNMels
		for p, s := range starts {
			copy(patchData[p*stride:(p+1)*stride], logMel[s*embedNMels:(s+embedPatchLen)*embedNMels])
		}
	}

	inShape := ort.NewShape(int64(nPatches), embedPatchLen, embedNMels)
	inTensor, err := ort.NewTensor(inShape, patchData)
	if err != nil {
		return nil, fmt.Errorf("create input tensor: %w", err)
	}
	defer inTensor.Destroy()

	outputs := []ort.Value{nil}
	if err := sess.Run([]ort.Value{inTensor}, outputs); err != nil {
		return nil, fmt.Errorf("onnx run: %w", err)
	}
	if outputs[0] == nil {
		return nil, fmt.Errorf("onnx returned nil embedding")
	}
	defer outputs[0].Destroy()

	outTensor, ok := outputs[0].(*ort.Tensor[float32])
	if !ok {
		return nil, fmt.Errorf("unexpected output tensor type %T", outputs[0])
	}
	shape := outTensor.GetShape()
	if len(shape) != 2 || shape[0] == 0 || shape[1] == 0 {
		return nil, fmt.Errorf("unexpected embedding shape %v", shape)
	}
	dim := int(shape[1])
	rawOut := outTensor.GetData()
	mean := make([]float32, dim)
	invN := float32(1.0 / float64(shape[0]))
	for p := range int(shape[0]) {
		base := p * dim
		for j := range dim {
			mean[j] += rawOut[base+j] * invN
		}
	}
	var normSq float64
	for _, v := range mean {
		normSq += float64(v) * float64(v)
	}
	invNorm := float32(1.0 / (math.Sqrt(normSq) + 1e-8))
	for i := range mean {
		mean[i] *= invNorm
	}
	return mean, nil
}

func encodeFloat32LE(v []float32) []byte {
	b := make([]byte, len(v)*4)
	for i, x := range v {
		binary.LittleEndian.PutUint32(b[i*4:i*4+4], math.Float32bits(x))
	}
	return b
}

func (s *Scanner) runEmbedPending() {
	type todoRow struct {
		ID        int
		RootDir   string
		LeftPath  string
		RightPath string
		Filename  string
	}
	var todo []todoRow
	if err := s.db.Raw(`
		SELECT t.id, a.root_dir, a.left_path, a.right_path, t.filename
		FROM tracks t
		JOIN albums a ON a.id = t.album_id
		WHERE t.id NOT IN (SELECT track_id FROM track_embeddings)
		ORDER BY t.id
	`).Scan(&todo).Error; err != nil {
		log.Printf("embed: query pending tracks: %v", err)
		return
	}
	if len(todo) == 0 {
		return
	}

	ortInitOnce.Do(func() {
		ortInitErr = s.initONNXRuntime()
	})
	if ortInitErr != nil {
		log.Printf("embed: init onnxruntime: %v", ortInitErr)
		return
	}

	opts, err := ort.NewSessionOptions()
	if err != nil {
		log.Printf("embed: session options: %v", err)
		return
	}
	defer opts.Destroy()
	threads := runtime.NumCPU()
	if threads > 4 {
		threads = 4
	}
	_ = opts.SetIntraOpNumThreads(threads)

	sess, err := ort.NewDynamicAdvancedSession(
		s.embedModelPath,
		[]string{"melspectrogram"},
		[]string{"embeddings"},
		opts,
	)
	if err != nil {
		log.Printf("embed: load model %q: %v", s.embedModelPath, err)
		return
	}
	defer sess.Destroy()

	start := time.Now()
	okCount := 0
	for _, r := range todo {
		absPath := filepath.Join(r.RootDir, r.LeftPath, r.RightPath, r.Filename)
		st, err := os.Stat(absPath)
		if err != nil {
			continue
		}
		vec, err := embedTrackWithSession(sess, absPath)
		if err != nil {
			log.Printf("embed: track %d (%s): %v", r.ID, r.Filename, err)
			continue
		}
		emb := db.TrackEmbedding{
			TrackID: r.ID,
			Mtime:   st.ModTime().Unix(),
			Dim:     len(vec),
			Vec:     encodeFloat32LE(vec),
		}
		if err := s.db.Where(db.TrackEmbedding{TrackID: r.ID}).Assign(emb).FirstOrCreate(&emb).Error; err != nil {
			log.Printf("embed: save track %d: %v", r.ID, err)
			continue
		}
		okCount++
		log.Printf("embed: [%d/%d] %s", okCount, len(todo), r.Filename)
	}
	log.Printf("embed: embedded %d/%d tracks in %v", okCount, len(todo), durSince(start))
}
