import { createApp } from 'vue'
import { createRouter, createWebHistory } from 'vue-router'
import App from './App.vue'
import Events from './pages/Events.vue'
import Seats from './pages/Seats.vue'
import OrderDetail from './pages/OrderDetail.vue'
import Orders from './pages/Orders.vue'
import Notifications from './pages/Notifications.vue'
import './style.css'

const router = createRouter({
  history: createWebHistory(),
  routes: [
    { path: '/', component: Events },
    { path: '/showtimes/:id/seats', component: Seats },
    { path: '/orders', component: Orders },
    { path: '/orders/:id', component: OrderDetail },
    { path: '/notifications', component: Notifications },
    { path: '/:missing(.*)*', redirect: '/' },
  ],
  scrollBehavior: () => ({ top: 0 }),
})
createApp(App).use(router).mount('#app')
