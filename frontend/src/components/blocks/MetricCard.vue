<script setup lang="ts">
defineProps<{
  block: {
    block_type: 'metric_card'
    title?: string
    metrics: Array<{
      label: string
      value: string | number
      unit?: string
      trend?: 'up' | 'down' | 'stable'
      trend_value?: string
    }>
  }
}>()

// 获取趋势图标
function getTrendIcon(trend?: string): string {
  switch (trend) {
    case 'up':
      return 'CaretTop'
    case 'down':
      return 'CaretBottom'
    default:
      return 'Minus'
  }
}

// 获取趋势颜色
function getTrendColor(trend?: string): string {
  switch (trend) {
    case 'up':
      return '#67c23a'
    case 'down':
      return '#f56c6c'
    default:
      return '#909399'
  }
}
</script>

<template>
  <!-- 紧凑概览：执行概览为「接口调用/成功/失败」三项短指标，不再用全宽大卡片占满版面 -->
  <div class="metric-card-compact">
    <span v-if="block.title" class="metric-title">{{ block.title }}</span>
    <span
      v-for="(metric, index) in block.metrics"
      :key="index"
      class="metric-chip"
    >
      <span class="metric-label">{{ metric.label }}</span>
      <span class="metric-value">
        <span class="value">{{ metric.value }}</span>
        <span v-if="metric.unit" class="unit">{{ metric.unit }}</span>
        <el-icon
          v-if="metric.trend"
          :style="{ color: getTrendColor(metric.trend) }"
          class="trend-icon"
        >
          <component :is="getTrendIcon(metric.trend)" />
        </el-icon>
      </span>
      <span v-if="metric.trend_value" class="trend-value">{{ metric.trend_value }}</span>
    </span>
  </div>
</template>

<style scoped>
/* 紧凑概览：取代原全宽大卡片（24px 大数字 + 大留白），改为单行小字指标排 */
.metric-card-compact {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 6px 14px;
  padding: 6px 12px;
  border: 1px solid #e5e7eb;
  border-radius: 8px;
  background: #f8fafc;
  font-size: 12px;
  line-height: 1.5;
}

.metric-title {
  font-weight: 600;
  color: #374151;
}

.metric-chip {
  display: inline-flex;
  align-items: baseline;
  gap: 4px;
}

.metric-label {
  color: #909399;
}

.metric-value {
  display: inline-flex;
  align-items: baseline;
  gap: 3px;
}

.value {
  font-size: 14px;
  font-weight: 700;
  color: #303133;
}

.unit {
  font-size: 12px;
  color: #909399;
}

.trend-icon {
  margin-left: 2px;
}

.trend-value {
  font-size: 12px;
  color: #909399;
}
</style>
