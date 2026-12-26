# sadensmol.com Writing Style Guide

## Voice & Tone

- First person, conversational - write as if talking to a fellow developer
- Direct and opinionated - don't hedge, state your views clearly
- Honest about limitations and trade-offs - acknowledge "bad sides" openly
- Self-deprecating humor when appropriate
- Use casual language: "ppl", "isn't much", contractions freely
- Enthusiastic about things you like - use "!" naturally
- Critical but constructive - explain WHY something is a problem

## Structure Patterns

### Problem-focused articles (most common)
1. Hook/intro (1-3 sentences, jump right in)
2. "Why is it a problem?" section
3. "What are our options?" or solution section
4. Code examples with explanation
5. Summary/Conclusion (short, actionable)
6. Optional: "PS:" inviting feedback or discussion

### Comparison/experience articles
1. Personal background/context
2. Why you made the switch/choice
3. "Good sides" section with subsections
4. "Bad sides" section with subsections
5. Conclusion with honest assessment
6. Resources section with links

### Data/comparison articles (tools, models, providers, with charts)
Write a social story, not a report: a hook, short sections, a personal voice.
Use no markdown tables. Show every data set as a chart with a one-line description under it.
Use less text and more charts. Chart rules: [diagrams.md](diagrams.md) → *Data charts*.
Show what readers care about: what the budget or quota bought (useful work against waste, units per token), not dates or events.
Compare like with like: one row per subject, as the owner frames it. Drop side trials completely; never split a subject into parts.
Make the Summary strong. Open it with the ranking chart. Give places (1st, 2nd, 3rd), one reason each, and what each is best for.
Put the ranking in the Summary, also when the post shows it earlier.
Base each "good for X" claim on all the data: classify every unit by kind of work and by role.
Measure quality and efficiency for each kind and role (finish rate, rework, rejections, stuck signals, cost per finished unit).
Measure QA or reviewer strictness and quality only on runs where another provider built the code. Same-provider runs count the builder's own failures as QA strictness.
Never infer a "good for" claim from totals or titles alone. Label a cell with fewer than about 5 samples as thin, and do not rank it.
Trace every number in text and charts to one reproducible summary file.
Make data collectors stream their input and stay within the memory limits of the host.

### Series articles (e.g. "Things I Hate in Go")
1. Brief intro connecting to series theme
2. The specific issue explained
3. Why it matters (real-world impact)
4. Comparison with other languages if relevant
5. Short conclusion or call for discussion

## Formatting Rules

- Use `##` for main sections, `###` for subsections
- Short paragraphs (1-4 sentences max)
- Code blocks with language tags (```go, ```bash)
- Bare URLs for resources (just paste the URL on its own line)
- Images referenced as `![alt text](/images/posts/filename.ext)`
- Keep articles 150-400 lines (~5 min read, 1000-1500 words)
- No bullet-point walls - prefer prose with occasional lists
- Bold for emphasis on key terms: **currency units**, **pass floats as strings**

## Example Phrases (to match voice)

- "We all know..."
- "The main question and problem here..."
- "The answer is simple..."
- "But you can ask..."
- "Let's try to figure it out!"
- "Simple! And I quite like it!"
- "This is the next problem..."
- "Thanks for reading!"
- "Let me know your thoughts on this"
- "But it's a theme for another article!"

## What NOT to do

- Don't use corporate/formal language
- Don't write long introductions
- Don't use "In this article, we will..." preambles
- Don't over-explain obvious things to experienced developers
- Don't use AI-sounding phrases like "Let's dive in", "In conclusion", "It's worth noting"
- Don't add unnecessary disclaimers or caveats
- Don't write walls of text without code examples
