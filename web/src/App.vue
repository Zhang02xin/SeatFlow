<script setup lang="ts">
import { ChevronDown, Ticket, UserRound } from 'lucide-vue-next'
import { buyer, changeBuyer } from './identity'
import { buyerOptions } from './domain'
</script>

<template>
  <header class="topbar">
    <div class="shell topbar-inner">
      <RouterLink class="brand" to="/" aria-label="SeatFlow 影院首页">
        <span class="brand-icon"><Ticket :size="20" :stroke-width="2.2" aria-hidden="true" /></span><span>SeatFlow</span>
      </RouterLink>
      <nav aria-label="主导航">
        <RouterLink to="/">电影</RouterLink><RouterLink to="/orders">我的订单</RouterLink><RouterLink to="/notifications">通知</RouterLink>
      </nav>
      <label class="buyer-control">
        <span class="buyer-note">开发演示身份</span>
        <span class="buyer-select">
          <UserRound :size="15" aria-hidden="true" />
          <select aria-label="开发演示身份" :value="buyer" @change="changeBuyer(($event.target as HTMLSelectElement).value)">
            <option v-for="id in buyerOptions" :key="id" :value="id">用户 {{ id }}</option>
          </select>
          <ChevronDown :size="14" aria-hidden="true" />
        </span>
      </label>
    </div>
  </header>
  <RouterView v-slot="{ Component, route }">
    <component :is="Component" :key="buyer + ':' + route.path" />
  </RouterView>
  <footer class="shell footer">
    <RouterLink class="brand footer-brand" to="/"><span class="brand-icon"><Ticket :size="16" aria-hidden="true" /></span>SeatFlow</RouterLink>
    <span>影院购票演示 · 开发身份不提供登录认证</span>
  </footer>
</template>
