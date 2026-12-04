package config

import "testing"

func TestValidateReviewTestCommand(t *testing.T) {
	for _, command := range []string{
		"npx --no-install vitest run",
		"npm run type-check",
		"pnpm run lint",
		"pnpm exec jest",
		"yarn run typecheck",
		"bun run check",
	} {
		if err := ValidateReviewTestCommand(command); err != nil {
			t.Errorf("%q: %v", command, err)
		}
	}
	for _, command := range []string{
		"",
		"make test",
		"sh -c x",
		"node x.js",
		"npx vitest",
		"npx --no-install",
		"npx --no-install -p pkg",
		"npx --no-install ./vitest",
		"npm run",
		"npm install left-pad",
		"npm exec vitest",
		"pnpm add left-pad",
		"pnpm exec ./x",
		"npm run $X",
		"npm run a;make",
		"npm run 'a b'",
	} {
		if err := ValidateReviewTestCommand(command); err == nil {
			t.Errorf("%q accepted", command)
		}
	}
}
