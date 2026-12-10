package aistudio

import (
	"bytes"
	_ "embed"

	sentencepiece "github.com/eliben/go-sentencepiece"
)

//go:embed gemma3.model
var geminiTokenizerModel []byte

var geminiTokenizer = loadGeminiTokenizer()

func loadGeminiTokenizer() *sentencepiece.Processor {
	processor, err := sentencepiece.NewProcessor(bytes.NewReader(geminiTokenizerModel))
	if err != nil {
		panic(err)
	}
	return processor
}

// localTextTokens 返回 value 的本地 Token 数：≥1 KB 的文本按内容经 tokenCounts 缓存（结果与直接分词相同），更短的直接分词
func localTextTokens(value string) int64 {
	if len(value) < tokenCountCacheMinBytes {
		tokenCounts.small.Add(1)
		tokenCounts.smallBytes.Add(uint64(len(value)))
		return encodedTextTokens(value)
	}
	return tokenCounts.count(value, encodedTextTokens)
}

// encodedTextTokens 用内置 tokenizer 分词并返回 Token 数（不经缓存）
func encodedTextTokens(value string) int64 {
	return int64(len(geminiTokenizer.Encode(value)))
}
