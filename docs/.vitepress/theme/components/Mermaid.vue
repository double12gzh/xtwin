<script setup lang="ts">
import { computed, nextTick, onMounted, ref, watch } from 'vue'
import { useData } from 'vitepress'

const props = defineProps<{
  code: string
}>()

const { isDark } = useData()
const svg = ref('')
const renderFailed = ref(false)
const decodedCode = computed(() => {
  try {
    return decodeURIComponent(props.code)
  } catch {
    return props.code
  }
})

let renderCounter = 0

async function renderDiagram() {
  if (typeof window === 'undefined') return
  try {
    const mermaidModule = await import('mermaid')
    const mermaid = mermaidModule.default
    mermaid.initialize({
      startOnLoad: false,
      theme: isDark.value ? 'dark' : 'default',
      securityLevel: 'loose'
    })
    renderCounter += 1
    const id = `xtwin-mermaid-${Date.now()}-${renderCounter}`
    const result = await mermaid.render(id, decodedCode.value)
    svg.value = result.svg
    renderFailed.value = false
  } catch {
    svg.value = ''
    renderFailed.value = true
  }
}

onMounted(async () => {
  await nextTick()
  await renderDiagram()
})

watch([() => props.code, isDark], () => {
  void renderDiagram()
})
</script>

<template>
  <div class="mermaid-diagram">
    <div v-if="svg" class="mermaid-svg" v-html="svg" />
    <pre v-else-if="renderFailed" class="mermaid-fallback"><code>{{ decodedCode }}</code></pre>
    <div v-else class="mermaid-loading">Rendering diagram...</div>
  </div>
</template>
